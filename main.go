package main

import (
	"context"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/gorilla/mux"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// ServerMode represents the server operating mode
type ServerMode int

const (
	HTTP ServerMode = iota
	Stdio
)

type server struct {
	legacyTokens       map[string]struct{}
	messageSecretsOnce sync.Once
	hasMessageSecrets  bool
	db                 *sqlx.DB
	router             *mux.Router
	exPath             string
	mode               ServerMode
	historySavesMu     sync.Mutex
	historySaves       map[historyChatKey]uint64
}

type historyChatKey struct {
	userID  string
	chatJID string
}

// historyTrimInterval runs the per-chat history trim on every Nth saved message (1 = every message).
var historyTrimInterval uint64 = 1

// Replace the global variables
var (
	address             = flag.String("address", "0.0.0.0", "Bind IP Address")
	port                = flag.String("port", "8080", "Listen Port")
	waDebug             = flag.String("wadebug", "", "Enable whatsmeow debug (INFO or DEBUG)")
	logType             = flag.String("logtype", "console", "Type of log output (console or json)")
	skipMedia           = flag.Bool("skipmedia", false, "Do not attempt to download media in messages")
	skipContacts        = flag.Bool("skipcontacts", false, "Do not store contacts and chat settings synced from WhatsApp")
	osName              = flag.String("osname", "Mac OS 10", "Connection OSName in Whatsapp")
	platformType        = flag.String("platformtype", "DESKTOP", "Device platform type (DESKTOP, IPAD, ANDROID_TABLET, IOS_PHONE, ANDROID_PHONE, etc.)")
	autoPresenceMode    = flag.String("autopresence", "available", "Automatic presence after connecting (available or unavailable)")
	poolFallbackMode    = flag.String("proxypoolfallback", "block", "When every proxy pool entry is full: block (refuse to connect) or direct (connect without a proxy)")
	colorOutput         = flag.Bool("color", false, "Enable colored output for console logs")
	sslcert             = flag.String("sslcertificate", "", "SSL Certificate File")
	sslprivkey          = flag.String("sslprivatekey", "", "SSL Certificate Private Key File")
	adminToken          = flag.String("admintoken", "", "Security Token to authorize admin actions (list/create/remove users)")
	globalEncryptionKey = flag.String("globalencryptionkey", "", "Encryption key for sensitive data (32 bytes)")
	globalHMACKey       = flag.String("globalhmackey", "", "Global HMAC key for webhook signing")
	globalWebhook       = flag.String("globalwebhook", "", "Global webhook URL to receive all events from all users")
	versionFlag         = flag.Bool("version", false, "Display version information and exit")
	mode                = flag.String("mode", "http", "Server mode: http or stdio")
	dataDir             = flag.String("datadir", "", "Data directory for database and session files (defaults to executable directory)")

	socketRecoveryEnabled   = flag.Bool("socketrecovery", true, "Recover sessions after closed socket send errors")
	appStateRecoveryEnabled = flag.Bool("appstaterecovery", true, "Recover app state collections that fail to sync (full resync, then a request to the primary device)")

	globalHMACKeyEncrypted []byte
	automaticPresence      = types.PresenceAvailable

	webhookRetryEnabled      = flag.Bool("webhookretry", true, "Enable webhook retry mechanism")
	webhookRetryCount        = flag.Int("retrycount", 5, "Number of times to retry failed webhooks")
	webhookRetryDelaySeconds = flag.Int("retrydelay", 30, "Delay in seconds between webhook retries")
	webhookErrorQueueName    = flag.String("errorqueue", "webhook_errors", "RabbitMQ queue name for failed webhooks")
	globalWebhookUseProxy    = flag.Bool("webhookuseproxy", true, "Route webhook deliveries through the per-user proxy when configured")
	webhookVerifyTLS         = flag.Bool("webhookverifytls", false, "Verify the TLS certificate of webhook receivers")

	container        *sqlstore.Container
	clientManager    = NewClientManager()
	killchannel      = make(map[string](chan bool))
	killchannelMu    sync.Mutex
	userinfocache    = cache.New(5*time.Minute, 10*time.Minute)
	lastMessageCache = cache.New(24*time.Hour, 24*time.Hour)
	globalHTTPClient = newSafeHTTPClient()
)

var privateIPBlocks []*net.IPNet

const version = "1.1.2"

func parseAutomaticPresence(value string) (types.Presence, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(types.PresenceAvailable):
		return types.PresenceAvailable, nil
	case string(types.PresenceUnavailable):
		return types.PresenceUnavailable, nil
	default:
		return "", fmt.Errorf("invalid automatic presence %q: expected available or unavailable", value)
	}
}

// killchannel maps a userID to its session goroutine's kill channel. It is
// accessed from HTTP request goroutines (Connect/Disconnect/logout/delete) and
// from the per-session startClient goroutine, so every map operation must be
// serialized through killchannelMu. The helpers below lock only around the map
// access itself — never while sending on or receiving from a channel — so a
// slow or absent receiver can never block another session.
func setKillChannel(userID string, ch chan bool) error {
	killchannelMu.Lock()
	defer killchannelMu.Unlock()
	// Shutdown cancels startupConnectCtx before taking this lock to collect
	// active sessions. Each reservation is either visible or rejected.
	if err := startupConnectCtx.Err(); err != nil {
		return err
	}
	killchannel[userID] = ch
	return nil
}

func getKillChannel(userID string) (chan bool, bool) {
	killchannelMu.Lock()
	ch, ok := killchannel[userID]
	killchannelMu.Unlock()
	return ch, ok
}

// deleteKillChannel removes userID's entry, but only if it still maps to ch.
// A session goroutine passes the channel it captured at startup; if a newer
// session has replaced the entry in the meantime (a reconnect for the same
// user), the map holds a different channel and this is a no-op. That stops a
// slow-cleanup goroutine from an old session deleting the live session's kill
// channel and leaving the new session unkillable.
func deleteKillChannel(userID string, ch chan bool) {
	killchannelMu.Lock()
	if current, ok := killchannel[userID]; ok && current == ch {
		delete(killchannel, userID)
	}
	killchannelMu.Unlock()
}

// signalKill delivers a non-blocking kill signal to userID's session goroutine,
// if one is registered. The channel is buffered (cap 1) so the send never
// blocks; the default guards a full buffer or a missing entry.
func signalKill(userID string) {
	ch, ok := getKillChannel(userID)
	if !ok {
		log.Debug().Str("userID", userID).Msg("signalKill: no kill channel registered (already cleaned up?)")
		return
	}
	clientManager.stopSocketRecovery(userID, true)
	select {
	case ch <- true:
	default:
	}
}

func newSafeHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("unexpected address format from http transport: %q: %w", addr, err)
				}

				ips, err := net.LookupIP(host)
				if err != nil {
					return nil, fmt.Errorf("failed to resolve host '%s': %w", host, err)
				}
				if len(ips) == 0 {
					return nil, fmt.Errorf("no IP addresses found for host: %s", host)
				}

				var (
					lastDialErr   error
					ssrfDetected  bool
					ssrfLastError error
				)

				for _, ip := range ips {
					if isPrivateOrLoopback(ip) {
						log.Warn().Str("ip", ip.String()).Str("host", host).Msg("SSRF attempt detected: refused to connect to private or local address")
						ssrfDetected = true
						if ssrfLastError == nil {
							ssrfLastError = fmt.Errorf("ssrf attempt detected: host '%s' resolves to one or more private IP addresses", host)
						}
						continue
					}

					dialer := &net.Dialer{
						Timeout:   4 * time.Second,
						KeepAlive: 30 * time.Second,
					}

					connAddr := net.JoinHostPort(ip.String(), port)
					conn, err := dialer.DialContext(ctx, network, connAddr)
					if err == nil {
						return conn, nil
					}
					lastDialErr = err
				}

				if lastDialErr != nil {
					return nil, lastDialErr
				}
				if ssrfDetected {
					return nil, ssrfLastError
				}
				if lastDialErr != nil {
					return nil, lastDialErr
				}
				return nil, fmt.Errorf("no dialable IP addresses found for host %s", host)
			},
		},
	}
}

func init() {
	for _, cidr := range []string{
		"0.0.0.0/8",      // RFC1122 "this network" (routes to localhost on Linux)
		"127.0.0.0/8",    // IPv4 loopback
		"10.0.0.0/8",     // RFC1918
		"172.16.0.0/12",  // RFC1918
		"192.168.0.0/16", // RFC1918
		"100.64.0.0/10",  // RFC6598 Carrier-Grade NAT
		"169.254.0.0/16", // RFC3927 link-local
		"::/128",         // IPv6 unspecified
		"::1/128",        // IPv6 loopback
		"fc00::/7",       // RFC4193 IPv6 Unique Local Address (private)
		"fe80::/10",      // IPv6 link-local
	} {
		_, block, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(fmt.Sprintf("Failed to parse CIDR string: %s: %v", cidr, err))
		}
		privateIPBlocks = append(privateIPBlocks, block)
	}
}

func isPrivateOrLoopback(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, block := range privateIPBlocks {
		if block.Contains(ip) {
			return true
		}
	}
	return false
}

func main() {
	// Configure logging after loading .env, before emitting startup messages.
	err := loadEnvAndConfigureLogging()
	if err != nil {
		log.Warn().Err(err).Msg("It was not possible to load the .env file (it may not exist).")
	}

	flag.Parse()
	if _, err := getMediaStore(); err != nil {
		log.Fatal().Err(err).Msg("Could not initialize media storage")
	}

	// Check for address in environment variable if flag is default or empty
	if *address == "0.0.0.0" || *address == "" {
		if v := os.Getenv("WUZAPI_ADDRESS"); v != "" {
			*address = v
			log.Info().Str("address", v).Msg("Address configured from environment variable")
		}
	}

	// Check for port in environment variable if flag is default or empty
	if *port == "8080" || *port == "" {
		if v := os.Getenv("WUZAPI_PORT"); v != "" {
			*port = v
			log.Info().Str("port", v).Msg("Port configured from environment variable")
		}
	}

	if v := os.Getenv("WEBHOOK_RETRY_ENABLED"); v != "" {
		*webhookRetryEnabled = strings.ToLower(v) == "true" || v == "1"
	}
	if v := os.Getenv("WEBHOOK_RETRY_COUNT"); v != "" {
		if count, err := strconv.Atoi(v); err == nil {
			*webhookRetryCount = count
		}
	}
	if v := os.Getenv("WEBHOOK_RETRY_DELAY_SECONDS"); v != "" {
		if delay, err := strconv.Atoi(v); err == nil {
			*webhookRetryDelaySeconds = delay
		}
	}
	if v := os.Getenv("WEBHOOK_ERROR_QUEUE_NAME"); v != "" {
		*webhookErrorQueueName = v
	}
	if v := os.Getenv("WUZAPI_WEBHOOK_USE_PROXY"); v != "" {
		*globalWebhookUseProxy = strings.ToLower(v) == "true" || v == "1"
	}
	if v := os.Getenv("WUZAPI_WEBHOOK_VERIFY_TLS"); v != "" {
		*webhookVerifyTLS = strings.ToLower(v) == "true" || v == "1"
	}

	if contactStoreSkipped() {
		log.Info().Msg("Contacts and chat settings synced from WhatsApp will not be stored")
	}

	log.Info().
		Bool("use_proxy_when_configured", *globalWebhookUseProxy).
		Msg("Webhook proxy routing policy configured")

	log.Info().
		Bool("verify_tls", *webhookVerifyTLS).
		Msg("Webhook TLS verification policy configured")

	log.Info().
		Bool("enabled", *webhookRetryEnabled).
		Int("count", *webhookRetryCount).
		Int("delay", *webhookRetryDelaySeconds).
		Str("queue", *webhookErrorQueueName).
		Msg("Webhook Retry Configured")

	// Override the OS name from the environment when configured.
	if v := os.Getenv("SESSION_DEVICE_NAME"); v != "" {
		*osName = v
	}

	// Override platformType from environment variable if set
	if v := os.Getenv("SESSION_PLATFORM_TYPE"); v != "" {
		*platformType = v
	}
	// Whatsmeow also reads these global properties in QR/passkey pairing.
	// Set the process-wide identity once, before any client goroutines start.
	store.DeviceProps.PlatformType = getPlatformTypeEnum(*platformType)
	store.DeviceProps.Os = osName

	if v := os.Getenv("WUZAPI_AUTO_PRESENCE"); v != "" {
		*autoPresenceMode = v
	}

	configuredPresence, err := parseAutomaticPresence(*autoPresenceMode)
	if err != nil {
		log.Fatal().Err(err).Msg("Invalid automatic session presence configuration")
	}
	automaticPresence = configuredPresence
	log.Info().Str("presence", string(automaticPresence)).Msg("Automatic session presence configured")

	if v := os.Getenv("WUZAPI_HISTORY_TRIM_INTERVAL"); v != "" {
		interval, err := strconv.ParseUint(v, 10, 64)
		if err != nil || interval == 0 {
			log.Fatal().Str("value", v).Msg("Invalid WUZAPI_HISTORY_TRIM_INTERVAL value")
		}
		historyTrimInterval = interval
		log.Info().Uint64("interval", interval).Msg("History trim interval configured")
	}

	if v := os.Getenv("WUZAPI_SOCKET_RECOVERY"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			log.Fatal().Err(err).Msg("Invalid WUZAPI_SOCKET_RECOVERY value")
		}
		*socketRecoveryEnabled = enabled
	}

	if v := os.Getenv("WUZAPI_APPSTATE_RECOVERY"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			log.Fatal().Err(err).Msg("Invalid WUZAPI_APPSTATE_RECOVERY value")
		}
		*appStateRecoveryEnabled = enabled
	}

	if v := os.Getenv("WUZAPI_PROXY_POOL_FALLBACK"); v != "" {
		*poolFallbackMode = v
	}
	configuredFallback, err := parseProxyPoolFallback(*poolFallbackMode)
	if err != nil {
		log.Fatal().Err(err).Msg("Invalid proxy pool fallback configuration")
	}
	proxyPoolFallback = configuredFallback
	log.Info().Str("fallback", string(proxyPoolFallback)).Msg("Proxy pool fallback configured")

	if *versionFlag {
		fmt.Printf("WuzAPI version %s\n", version)
		os.Exit(0)
	}

	// In stdio mode, always log to stderr to avoid interfering with JSON responses on stdout
	logOutput := os.Stdout
	if *mode == "stdio" {
		logOutput = os.Stderr
	}

	if *logType == "json" {
		log.Logger = zerolog.New(logOutput).
			With().
			Timestamp().
			Str("role", filepath.Base(os.Args[0])).
			Logger()
	} else {
		output := zerolog.ConsoleWriter{
			Out:        logOutput,
			TimeFormat: "2006-01-02 15:04:05 -07:00",
			NoColor:    !*colorOutput,
		}

		output.FormatLevel = func(i interface{}) string {
			if i == nil {
				return ""
			}
			lvl := strings.ToUpper(i.(string))
			switch lvl {
			case "DEBUG":
				return "\x1b[34m" + lvl + "\x1b[0m"
			case "INFO":
				return "\x1b[32m" + lvl + "\x1b[0m"
			case "WARN":
				return "\x1b[33m" + lvl + "\x1b[0m"
			case "ERROR", "FATAL", "PANIC":
				return "\x1b[31m" + lvl + "\x1b[0m"
			default:
				return lvl
			}
		}

		log.Logger = zerolog.New(output).
			With().
			Timestamp().
			Str("role", filepath.Base(os.Args[0])).
			Logger()
	}

	// Setup timezone (after logger is configured)
	tz := os.Getenv("TZ")
	if tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			log.Warn().Err(err).Msgf("It was not possible to define TZ=%q, using UTC", tz)
		} else {
			time.Local = loc
			log.Info().Str("TZ", tz).Msg("Timezone defined")
		}
	}

	if *adminToken == "" {
		if v := os.Getenv("WUZAPI_ADMIN_TOKEN"); v != "" {
			*adminToken = v
		} else {
			// Generate a random token if none provided
			const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
			b := make([]byte, 32)
			for i := range b {
				b[i] = charset[rand.Intn(len(charset))]
			}
			*adminToken = string(b)
			log.Warn().Msg("No admin token provided, generated a temporary random one. Set WUZAPI_ADMIN_TOKEN or -admintoken to configure admin access.")
		}
	}

	if *globalEncryptionKey == "" {
		if v := os.Getenv("WUZAPI_GLOBAL_ENCRYPTION_KEY"); v != "" {
			*globalEncryptionKey = v
			log.Info().Msg("Encryption key loaded from environment variable")
		} else {
			// Generate a random key if none provided
			const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
			b := make([]byte, 32)
			for i := range b {
				b[i] = charset[rand.Intn(len(charset))]
			}
			*globalEncryptionKey = string(b)
			log.Warn().Msg("No WUZAPI_GLOBAL_ENCRYPTION_KEY provided, generated a temporary random one. " +
				"Configure a persistent WUZAPI_GLOBAL_ENCRYPTION_KEY before storing encrypted data; data encrypted with this temporary key cannot be recovered after restart.")
		}
	}

	// Check for global webhook in environment variable
	if *globalWebhook == "" {
		if v := os.Getenv("WUZAPI_GLOBAL_WEBHOOK"); v != "" {
			*globalWebhook = v
			log.Info().Msg("Global webhook configured from environment variable")
		}
	} else {
		log.Info().Msg("Global webhook configured from command line")
	}

	// Check for global HMAC key in environment variable
	if *globalHMACKey == "" {
		if v := os.Getenv("WUZAPI_GLOBAL_HMAC_KEY"); v != "" {
			*globalHMACKey = v
			log.Info().Msg("Global HMAC key configured from environment variable")
		} else {
			// Generate a random key if none provided
			const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
			b := make([]byte, 32)
			for i := range b {
				b[i] = charset[rand.Intn(len(charset))]
			}
			*globalHMACKey = string(b)
			log.Warn().Msg("No WUZAPI_GLOBAL_HMAC_KEY provided, generated a temporary random one. Set WUZAPI_GLOBAL_HMAC_KEY to configure webhook signature verification.")
		}

	} else {
		log.Info().Msg("Global HMAC key configured from command line")
	}

	globalHMACKeyEncrypted, err = encryptHMACKey(*globalHMACKey)
	if err != nil {
		log.Error().Err(err).Msg("Failed to encrypt global HMAC key")
	} else {
		log.Info().Msg("Global HMAC key encrypted successfully")
	}

	InitRabbitMQ()

	ex, err := os.Executable()
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to get executable path")
		panic(err)
	}
	exPath := filepath.Dir(ex)

	db, err := InitializeDatabase(exPath, *dataDir)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize database")
		os.Exit(1)
	}
	// Defer cleanup of the database connection
	defer func() {
		if err := db.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close database connection")
		}
	}()

	// Set DB reference in S3Manager for lazy client initialization
	GetS3Manager().SetDB(db)

	var dbLog waLog.Logger
	if *waDebug != "" {
		dbLog = waLog.Stdout("Database", *waDebug, *colorOutput)
	}

	// Get database configuration
	config := getDatabaseConfig(exPath, *dataDir)
	var storeConnStr string
	if config.Type == "postgres" {
		storeConnStr = fmt.Sprintf(
			"user=%s password=%s dbname=%s host=%s port=%s sslmode=%s",
			config.User, config.Password, config.Name, config.Host, config.Port, config.SSLMode,
		)
		container, err = sqlstore.New(context.Background(), "postgres", storeConnStr, dbLog)
	} else {
		storeConnStr = "file:" + filepath.ToSlash(filepath.Join(config.Path, "main.db")) + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)"
		container, err = sqlstore.New(context.Background(), "sqlite", storeConnStr, dbLog)
	}

	if err != nil {
		log.Fatal().Err(err).Msg("Error creating sqlstore")
		os.Exit(1)
	}

	// Initialize the schema
	if err = initializeSchema(db); err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize schema")
		// Perform cleanup before exiting
		if err := db.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close database connection during cleanup")
		}
		os.Exit(1)
	}

	if disappearingMessagesEnabled() {
		disappearing = newDisappearingStore(db)
	}

	serverMode := HTTP
	if *mode == "stdio" {
		serverMode = Stdio
	}

	s := &server{
		router: mux.NewRouter(),
		db:     db,
		exPath: exPath,
		mode:   serverMode,
	}
	if err := s.loadLegacyTokens(); err != nil {
		log.Fatal().Err(err).Msg("Failed to check legacy user token lengths")
	}
	s.routes()

	s.connectOnStartup()

	// Start background cleanup of stale passkey pairing states (needed for both modes)
	startPasskeyCleanup()

	var runErr error
	if serverMode == Stdio {
		runErr = startStdioMode(s)
	} else {
		runErr = startHTTPMode(s)
	}
	if container != nil {
		if err := container.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close sqlstore container")
		}
	}
	if runErr != nil {
		if err := db.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close database connection")
		}
		os.Exit(1)
	}
}

func shutdownActiveSessions(timeout time.Duration) {
	killchannelMu.Lock()
	userIDs := make([]string, 0, len(killchannel))
	for userID := range killchannel {
		userIDs = append(userIDs, userID)
	}
	killchannelMu.Unlock()

	for _, userID := range userIDs {
		signalKill(userID)
	}
	if len(userIDs) == 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		killchannelMu.Lock()
		remaining := len(killchannel)
		killchannelMu.Unlock()
		if remaining == 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	killchannelMu.Lock()
	remaining := len(killchannel)
	killchannelMu.Unlock()
	if remaining > 0 {
		log.Warn().Int("remaining_sessions", remaining).Msg("Timed out waiting for active sessions to stop")
	}
}

// Close admission before draining HTTP. The reservation check under
// killchannelMu ensures even an in-flight startup cannot miss the snapshot.
// Give each cleanup phase its own budget, including after an HTTP timeout.
func shutdownServer(ctx context.Context, srv *http.Server) error {
	stopStartupConnect()
	var httpErr error
	if srv != nil {
		httpErr = srv.Shutdown(ctx)
	}
	shutdownActiveSessions(5 * time.Second)
	mediaCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdownMedia(mediaCtx); err != nil {
		log.Error().Err(err).Msg("Media shutdown did not finish")
	}
	CloseRabbitMQ()
	return httpErr
}

func startHTTPMode(s *server) error {
	srv := &http.Server{
		Addr:              *address + ":" + *port,
		Handler:           s.router,
		ReadHeaderTimeout: 20 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       180 * time.Second,
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(done)

	srvErrCh := make(chan error, 1)
	go func() {
		if *sslcert != "" {
			if *sslprivkey != "" {
				if _, err := os.Stat(*sslcert); os.IsNotExist(err) {
					srvErrCh <- fmt.Errorf("SSL certificate file does not exist: %w", err)
					return
				}
				if _, err := os.Stat(*sslprivkey); os.IsNotExist(err) {
					srvErrCh <- fmt.Errorf("SSL private key file does not exist: %w", err)
					return
				}
			}
			if err := srv.ListenAndServeTLS(*sslcert, *sslprivkey); err != nil && err != http.ErrServerClosed {
				srvErrCh <- fmt.Errorf("HTTPS server failed to start: %w", err)
				return
			}
		} else {
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				srvErrCh <- fmt.Errorf("HTTP server failed to start: %w", err)
				return
			}
		}
	}()
	log.Info().Str("address", *address).Str("port", *port).Msg("Server started. Waiting for connections...")

	select {
	case err := <-srvErrCh:
		log.Error().Err(err).Msg("HTTP listener error")
		_ = shutdownServer(context.Background(), nil)
		return err
	case <-done:
		log.Warn().Msg("Stopping server...")
		httpCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer httpCancel()
		if err := shutdownServer(httpCtx, srv); err != nil {
			log.Error().Err(err).Msg("Failed to stop server")
			return err
		}
		log.Info().Msg("Server Exited Properly")
		return nil
	}
}

func startStdioMode(s *server) error {
	stdioServer := NewStdioServer(s)
	err := stdioServer.Start()
	_ = shutdownServer(context.Background(), nil)
	if err != nil {
		log.Error().Err(err).Msg("Stdio server error")
		return err
	}
	log.Info().Msg("Stdio server exited properly")
	return nil
}
