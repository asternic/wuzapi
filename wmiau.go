package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/jmoiron/sqlx"
	"github.com/mdp/qrterminal/v3"
	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog/log"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/net/proxy"
	"sync"
)

// historySpecialMessage classifies non-text messages so they are retained in history.
func historySpecialMessage(msg *waE2E.Message) (string, string) {
	switch {
	case msg.GetEventMessage() != nil:
		name := msg.GetEventMessage().GetName()
		if name == "" {
			name = ":event:"
		}
		return "event", name
	case msg.GetEventInviteMessage() != nil:
		return "event_invite", msg.GetEventInviteMessage().GetEventTitle()
	case msg.GetProductMessage() != nil:
		return "product", msg.GetProductMessage().GetProduct().GetTitle()
	case msg.GetInteractiveMessage() != nil:
		body := msg.GetInteractiveMessage().GetBody().GetText()
		if body == "" {
			body = ":interactive:"
		}
		return "interactive", body
	case msg.GetInteractiveResponseMessage() != nil:
		return "interactive_response", msg.GetInteractiveResponseMessage().GetBody().GetText()
	case msg.GetOrderMessage() != nil:
		return "order", msg.GetOrderMessage().GetOrderTitle()
	case msg.GetTemplateMessage() != nil:
		body := templateMessageText(msg.GetTemplateMessage())
		if body == "" {
			body = ":template:"
		}
		return "template", body
	case msg.GetListMessage() != nil:
		body := msg.GetListMessage().GetDescription()
		if body == "" {
			body = msg.GetListMessage().GetTitle()
		}
		if body == "" {
			body = ":list:"
		}
		return "list", body
	case msg.GetButtonsMessage() != nil:
		body := msg.GetButtonsMessage().GetContentText()
		if body == "" {
			body = ":buttons:"
		}
		return "buttons", body
	case msg.GetTemplateButtonReplyMessage() != nil:
		reply := msg.GetTemplateButtonReplyMessage()
		if text := reply.GetSelectedDisplayText(); text != "" {
			return "template_button_reply", text
		}
		return "template_button_reply", reply.GetSelectedID()
	case msg.GetButtonsResponseMessage() != nil:
		return "buttons_response", msg.GetButtonsResponseMessage().GetSelectedButtonID()
	case msg.GetListResponseMessage() != nil:
		return "list_response", msg.GetListResponseMessage().GetSingleSelectReply().GetSelectedRowID()
	}
	return "", ""
}

// templateMessageText returns the body text of a business template message,
// whichever of its formats carries the content.
func templateMessageText(tpl *waE2E.TemplateMessage) string {
	if text := tpl.GetHydratedTemplate().GetHydratedContentText(); text != "" {
		return text
	}
	if text := tpl.GetHydratedFourRowTemplate().GetHydratedContentText(); text != "" {
		return text
	}
	return tpl.GetInteractiveMessageTemplate().GetBody().GetText()
}

// db field declaration as *sqlx.DB
type MyClient struct {
	WAClient       *whatsmeow.Client
	eventHandlerID uint32
	userID         string
	// Protected by sessionTokenLock(userID) after registration.
	token string
	db    *sqlx.DB
	s     *server
	// Repairs app state collections that fail to sync; nil in tests that build MyClient by hand.
	appStateRecovery *appStateRecovery
	historySource    atomic.Pointer[historySyncSource]
	observedPhones   sessionPhones
}

func (mycli *MyClient) getToken() string {
	mu := sessionTokenLock(mycli.userID)
	mu.RLock()
	defer mu.RUnlock()
	return mycli.token
}

// Startup may have spent time resolving a device since authentication.
// Read the committed credential and publish the client as one operation.
func (s *server) registerLiveClient(ctx context.Context, c *MyClient) error {
	mu := sessionTokenLock(c.userID)
	mu.Lock()
	defer mu.Unlock()
	if err := s.db.GetContext(ctx, &c.token, "SELECT token FROM users WHERE id=$1", c.userID); err != nil {
		return err
	}
	clientManager.SetMyClient(c.userID, c)
	return nil
}

func (mycli *MyClient) currentUserInfo() (Values, bool) {
	mu := sessionTokenLock(mycli.userID)
	mu.RLock()
	defer mu.RUnlock()
	tok := mycli.token
	if tok == "" || mycli.userID == "" {
		return Values{}, false
	}
	var info Values
	var found bool
	if cached, ok := userinfocache.Get(tok); ok {
		info, found = cached.(Values)
	} else if mycli.s != nil && mycli.s.db != nil {
		var err error
		info, found, err = mycli.s.cachedUserInfo(context.Background(), tok)
		if err != nil {
			log.Warn().Err(err).Str("userID", mycli.userID).Msg("Cannot load session settings")
			return Values{}, false
		}
	}
	if !found || info.Get("Id") != mycli.userID {
		return Values{}, false
	}
	return info, true
}

// safeGo runs fn in a new goroutine with a defer recover so a panic inside
// fire-and-forget side-effects (webhook delivery, MQ push) cannot crash
// the whole process. Losing one delivery is preferable to taking wuzapi
// down for every connected user.
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().
					Str("goroutine", name).
					Interface("panic", r).
					Str("stack", string(debug.Stack())).
					Msg("panic recovered in goroutine")
			}
		}()
		fn()
	}()
}

// PendingPasskeyState holds the state of an in-progress passkey pairing.
type PendingPasskeyState struct {
	Request      *events.PairPasskeyRequest
	Confirmation *events.PairPasskeyConfirmation
	Client       *whatsmeow.Client
	CreatedAt    time.Time
	confirming   bool // guarded by pendingPasskeyMu
}

// passkeyStateTTL is how long a pending passkey request lives before being
// automatically cleaned up. WhatsApp challenges typically expire after
// ~10 minutes; we keep a generous margin.
const passkeyStateTTL = 15 * time.Minute

var (
	pendingPasskeyMu       sync.Mutex
	pendingPasskeyRequests = make(map[string]*PendingPasskeyState) // keyed by userID
)

// startPasskeyCleanup runs a background goroutine that periodically removes
// stale pending passkey states. Call this once during server initialization.
func startPasskeyCleanup() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			pendingPasskeyMu.Lock()
			now := time.Now()
			for userID, state := range pendingPasskeyRequests {
				if now.Sub(state.CreatedAt) > passkeyStateTTL {
					delete(pendingPasskeyRequests, userID)
					log.Info().Str("userID", userID).Msg("Passkey state expired and cleaned up")
				}
			}
			pendingPasskeyMu.Unlock()
		}
	}()
}

func storePendingPasskey(userID string, state *PendingPasskeyState) {
	state.CreatedAt = time.Now()
	pendingPasskeyMu.Lock()
	pendingPasskeyRequests[userID] = state
	pendingPasskeyMu.Unlock()
}

// A request body or a WhatsApp round trip can outlive its pairing attempt.
func consumePendingPasskey(userID string, expected *PendingPasskeyState) bool {
	pendingPasskeyMu.Lock()
	defer pendingPasskeyMu.Unlock()
	if expected == nil || pendingPasskeyRequests[userID] != expected {
		return false
	}
	delete(pendingPasskeyRequests, userID)
	return true
}

func beginPasskeyConfirmation(userID string, state *PendingPasskeyState) bool {
	pendingPasskeyMu.Lock()
	defer pendingPasskeyMu.Unlock()
	if state == nil || state.Confirmation == nil || state.Client == nil || pendingPasskeyRequests[userID] != state || state.confirming {
		return false
	}
	state.confirming = true
	return true
}

func endPasskeyConfirmation(userID string, state *PendingPasskeyState, success bool) {
	pendingPasskeyMu.Lock()
	defer pendingPasskeyMu.Unlock()
	if pendingPasskeyRequests[userID] != state {
		return
	}
	if success {
		delete(pendingPasskeyRequests, userID)
	} else {
		state.confirming = false
	}
}

// deletePendingPasskeyForClient drops the user's pending passkey request if it
// was received by client. A request can only be answered through the client
// that received it, so once that client stops, the request is dead: keeping it
// makes /session/passkey-status report a challenge that /session/passkey-response
// then fails with "failed to get companion ref: websocket not connected".
// A request from a newer client is left alone.
func deletePendingPasskeyForClient(userID string, client *whatsmeow.Client) {
	pendingPasskeyMu.Lock()
	defer pendingPasskeyMu.Unlock()
	if state, ok := pendingPasskeyRequests[userID]; ok && state.Client == client {
		delete(pendingPasskeyRequests, userID)
		log.Info().Str("userID", userID).Msg("Dropped pending passkey request of stopped client")
	}
}

// peekPendingPasskey checks if there is a pending passkey request for this user
// WITHOUT consuming it. Used by /session/qr, /session/passkey-status, and
// /session/passkey-confirm.
func peekPendingPasskey(userID string) *PendingPasskeyState {
	pendingPasskeyMu.Lock()
	state, ok := pendingPasskeyRequests[userID]
	pendingPasskeyMu.Unlock()
	if !ok {
		return nil
	}
	return state
}

// ensureS3ClientForUser loads S3 config from DB and initializes client if not already present (lazy init for reconnect-after-restart)
func ensureS3ClientForUser(userID string) {
	GetS3Manager().EnsureClientFromDB(userID)
}

func sendToGlobalWebHookWithClient(client *resty.Client, jsonData []byte, userID string, instanceName string) {
	if *globalWebhook != "" {
		log.Info().Msg("Calling global webhook")
		// Add extra information for the global webhook
		globalData := map[string]string{
			"jsonData":     string(jsonData),
			"userID":       userID,
			"instanceName": instanceName,
		}
		postHookWithHmac(client, *globalWebhook, globalData, userID, globalHMACKeyEncrypted)
	}
}

func sendToUserWebHookWithHmac(webhookurl string, path string, jsonData []byte, userID string, instanceName string, encryptedHmacKey []byte) {
	data := map[string]string{
		"jsonData":     string(jsonData),
		"userID":       userID,
		"instanceName": instanceName,
	}

	// Pairing events can contain QR data and passkey codes. Log metadata only.
	log.Debug().
		Str("userID", userID).
		Int("jsonDataBytes", len(jsonData)).
		Msg("Data being sent to webhook")

	if webhookurl != "" {
		log.Info().Msg("Calling user webhook")

		if path == "" {
			// Look the client up now: a LoggedOut signals the kill right after
			// this returns, and the session's teardown deletes the client before
			// the goroutine would read it.
			client := clientManager.GetHTTPClient(userID)
			safeGo("callHookWithHmac", func() { postHookWithHmac(client, webhookurl, data, userID, encryptedHmacKey) })
		} else {
			if err := callHookFileWithHmac(webhookurl, data, userID, path, encryptedHmacKey); err != nil {
				log.Error().Err(err).Msg("Error calling hook file")
			}
		}
	} else {
		// Debug, not Warn: a session with no webhook configured is a supported
		// setup (RabbitMQ-only, or polling), not a problem to report once per
		// event.
		log.Debug().Str("userid", userID).Msg("No webhook set for user")
	}
}

func userSubscriptions(currentEvents string) []string {
	// Update client subscriptions if changed
	eventarray := strings.Split(currentEvents, ",")
	var subscribedEvents []string
	if len(eventarray) == 1 && eventarray[0] == "" {
		subscribedEvents = []string{}
	} else {
		for _, arg := range eventarray {
			arg = strings.TrimSpace(arg)
			if arg != "" && Find(supportedEventTypes, arg) {
				subscribedEvents = append(subscribedEvents, arg)
			}
		}
	}

	return subscribedEvents
}

// pollVoteEvent builds the PollVote webhook event for a vote received in a
// Message event. It carries the fields of the "pollVote" entry of the Message
// event plus who voted and where.
func pollVoteEvent(info *types.MessageInfo, pollVote map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"type":              "PollVote",
		"pollCreationMsgID": pollVote["pollCreationMsgID"],
		"chat":              info.Chat.String(),
		"sender":            info.Sender.String(),
		"isFromMe":          info.IsFromMe,
		"timestamp":         info.Timestamp.Unix(),
		"selectedOptions":   pollVote["selectedOptions"],
		"selectedHashesB64": pollVote["selectedHashesB64"],
		"event":             nil,
	}
}

func sendEventWithWebHook(mycli *MyClient, postmap map[string]interface{}, path string) {
	// Cached Values are immutable. Retain one version through serialization
	// and asynchronous delivery, even if the user rotates credentials.
	info, ok := mycli.currentUserInfo()
	if !ok {
		log.Warn().Str("userID", mycli.userID).Msg("Could not call webhook without matching session settings")
		return
	}
	webhookurl := info.Get("Webhook")
	instance := info.Get("Name")
	subscribedEvents := userSubscriptions(info.Get("Events"))

	eventType, ok := postmap["type"].(string)
	if !ok {
		log.Error().Msg("Event type is not a string in postmap")
		return
	}

	// Log subscription details for debugging
	log.Debug().
		Str("userID", mycli.userID).
		Str("eventType", eventType).
		Strs("subscribedEvents", subscribedEvents).
		Msg("Checking event subscription")

	// Check if the current event is in the subscriptions
	checkIfSubscribedInEvent := checkIfSubscribedToEvent(subscribedEvents, postmap["type"].(string), mycli.userID)
	if !checkIfSubscribedInEvent {
		return
	}

	// In stdio mode, send as JSON-RPC notification instead of HTTP webhook
	if mycli.s != nil && mycli.s.mode == Stdio {
		mycli.s.SendNotification(eventType, postmap)
		return
	}

	if _, ok := postmap["base64"].(*mediaFile); ok {
		sendMediaEvent(mycli, postmap, info)
		return
	}

	// Prepare webhook data
	jsonData, err := json.Marshal(postmap)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal postmap to JSON")
		return
	}

	encryptedHmacKey, err := base64.StdEncoding.DecodeString(info.Get("HmacKeyEncrypted"))
	if err != nil {
		log.Error().Err(err).Msg("Failed to decode HMAC key from cache")
		return
	}
	sendToUserWebHookWithHmac(webhookurl, path, jsonData, mycli.userID, instance, encryptedHmacKey)

	// Capture HTTP client synchronously so terminal events (LoggedOut/QRTimeout)
	// still reach the global webhook if session teardown removes the client.
	httpClient := clientManager.GetHTTPClient(mycli.userID)
	safeGo("sendToGlobalWebHook", func() {
		sendToGlobalWebHookWithClient(httpClient, jsonData, mycli.userID, instance)
	})

	// API sends already publish the legacy Message event in
	// publishSentMessageEvent. SendMessage adds webhook/stdio delivery only.
	if eventType != "SendMessage" {
		publish := publishEventToRabbit
		safeGo("sendToGlobalRabbit", func() { publish(jsonData, instance, mycli.userID) })
	}
}

func checkIfSubscribedToEvent(subscribedEvents []string, eventType string, userId string) bool {
	if !Find(subscribedEvents, eventType) && !Find(subscribedEvents, "All") {
		// Debug, not Warn: subscribing to a subset of the events is the normal
		// setup, so this fires once per discarded event. On a 150-session
		// instance these two notices were ~90% of every line left at
		// LOG_LEVEL=warn, rotating the log file every couple of minutes and
		// taking the real warnings with them.
		log.Debug().
			Str("type", eventType).
			Strs("subscribedEvents", subscribedEvents).
			Str("userID", userId).
			Msg("Skipping webhook. Not subscribed for this type")
		return false
	}
	return true
}

// Connects to Whatsapp Websocket on server startup if last state was connected
func (s *server) connectOnStartup() {
	// Apply staging only to starts inside the configured window.
	if settings := startupConnectSettingsFromEnv(); settings.Gap > 0 {
		if settings.windowEnded(time.Now()) {
			log.Info().Time("until", settings.Until).Msg("Staged startup connect window ended; connecting every session at once")
		} else {
			s.stagedStartupConnect(settings)
			return
		}
	}
	// Materialize the rows before starting sessions: cache loading and reservation
	// both query the database and must work with a single available connection.
	var users []startupUser
	if err := s.db.Select(&users, "SELECT id,name,token FROM users WHERE connected=1"); err != nil {
		log.Error().Err(err).Msg("DB Problem")
		return
	}
	for _, user := range users {
		_ = s.connectStartupUser(user)
	}
}

// connectStartupUser starts the session of one connected=1 user. It returns the error of
// prepareClientStart (errSessionActive when the user already has a session) after logging it.
func (s *server) connectStartupUser(u startupUser) error {
	info, found, err := s.cachedUserInfo(context.Background(), u.Token)
	if err != nil || !found || info.Get("Id") != u.ID {
		log.Warn().Err(err).Str("user_id", u.ID).Msg("Skipping unavailable startup user")
		if err != nil {
			return err
		}
		return errors.New("startup user is unavailable")
	}
	txtid, token, jid, events := info.Get("Id"), u.Token, info.Get("Jid"), info.Get("Events")
	log.Info().Str("userid", txtid).Msg("Connect to Whatsapp on startup")
	// Gets and set subscription to webhook events
	eventarray := strings.Split(events, ",")

	var subscribedEvents []string
	if len(eventarray) == 1 && eventarray[0] == "" {
		subscribedEvents = []string{}
	} else {
		for _, arg := range eventarray {
			if !Find(supportedEventTypes, arg) {
				log.Warn().Str("Type", arg).Msg("Event type discarded")
				continue
			}
			if !Find(subscribedEvents, arg) {
				subscribedEvents = append(subscribedEvents, arg)
			}
		}

	}
	eventstring := strings.Join(subscribedEvents, ",")
	log.Info().Str("events", eventstring).Str("jid", jid).Msg("Attempt to connect")
	kill, _, err := s.prepareClientStart(txtid, false)
	if err != nil {
		log.Warn().Err(err).Str("user_id", txtid).Msg("Skipping startup reconnect")
		return err
	}
	go s.startClient(txtid, jid, token, kill)

	// Initialize S3 client if configured
	go func(userID string) {
		GetS3Manager().EnsureClientFromDB(userID)
	}(txtid)
	return nil
}

func parseJID(arg string) (types.JID, bool) {
	if arg == "" {
		return types.JID{}, false
	}
	if strings.Count(arg, "@") > 1 || strings.HasSuffix(arg, "@") || arg == "+" {
		return types.EmptyJID, false
	}
	if strings.HasSuffix(arg, "@lid") {
		return parseUserInfoJID(arg)
	}
	if arg[0] == '+' {
		arg = arg[1:]
	}
	if !strings.ContainsRune(arg, '@') {
		return types.NewJID(arg, types.DefaultUserServer), true
	} else {
		recipient, err := types.ParseJID(arg)
		if err != nil {
			log.Error().Err(err).Msg("Invalid JID")
			return recipient, false
		} else if recipient.User == "" {
			log.Error().Err(err).Msg("Invalid JID no server specified")
			return recipient, false
		}
		return recipient, true
	}
}

// jidUserKey returns the phone/account part shared by users.jid and
// whatsmeow_device.jid even when formats differ (380...:8@ vs 380...@).
func jidUserKey(jid string) string {
	if jid == "" {
		return ""
	}
	userPart := strings.SplitN(jid, "@", 2)[0]
	return strings.SplitN(userPart, ":", 2)[0]
}

func canonicalStoreJID(deviceStore *store.Device) string {
	if deviceStore == nil || deviceStore.ID == nil {
		return ""
	}
	return deviceStore.ID.ToNonAD().String()
}

func (s *server) syncUserJID(userID, token, oldJID, newJID string) {
	if newJID == "" || newJID == oldJID {
		return
	}
	if _, err := s.db.Exec(`UPDATE users SET jid=$1 WHERE id=$2`, newJID, userID); err != nil {
		log.Warn().Err(err).Str("user_id", userID).Msg("Failed to sync jid from device store")
		return
	}
	if token != "" {
		updateOwnedUserInfo(token, userID, map[string]string{"Jid": newJID})
	}
	log.Info().Str("user_id", userID).Str("old_jid", oldJID).Str("resolved_jid", newJID).Msg("Synced user jid from whatsmeow store")
}

// getPlatformTypeEnum converts a platform type string to the corresponding DeviceProps enum
// Returns DESKTOP as default if the string doesn't match any known type
func getPlatformTypeEnum(platformType string) *waCompanionReg.DeviceProps_PlatformType {
	platformType = strings.ToUpper(strings.TrimSpace(platformType))

	switch platformType {
	case "UNKNOWN":
		return waCompanionReg.DeviceProps_UNKNOWN.Enum()
	case "CHROME":
		return waCompanionReg.DeviceProps_CHROME.Enum()
	case "FIREFOX":
		return waCompanionReg.DeviceProps_FIREFOX.Enum()
	case "IE":
		return waCompanionReg.DeviceProps_IE.Enum()
	case "OPERA":
		return waCompanionReg.DeviceProps_OPERA.Enum()
	case "SAFARI":
		return waCompanionReg.DeviceProps_SAFARI.Enum()
	case "EDGE":
		return waCompanionReg.DeviceProps_EDGE.Enum()
	case "DESKTOP":
		return waCompanionReg.DeviceProps_DESKTOP.Enum()
	case "IPAD":
		return waCompanionReg.DeviceProps_IPAD.Enum()
	case "ANDROID_TABLET":
		return waCompanionReg.DeviceProps_ANDROID_TABLET.Enum()
	case "OHANA":
		return waCompanionReg.DeviceProps_OHANA.Enum()
	case "ALOHA":
		return waCompanionReg.DeviceProps_ALOHA.Enum()
	case "CATALINA":
		return waCompanionReg.DeviceProps_CATALINA.Enum()
	case "TCL_TV":
		return waCompanionReg.DeviceProps_TCL_TV.Enum()
	case "IOS_PHONE":
		return waCompanionReg.DeviceProps_IOS_PHONE.Enum()
	case "IOS_CATALYST":
		return waCompanionReg.DeviceProps_IOS_CATALYST.Enum()
	case "ANDROID_PHONE":
		return waCompanionReg.DeviceProps_ANDROID_PHONE.Enum()
	case "ANDROID_AMBIGUOUS":
		return waCompanionReg.DeviceProps_ANDROID_AMBIGUOUS.Enum()
	case "WEAR_OS":
		return waCompanionReg.DeviceProps_WEAR_OS.Enum()
	case "AR_WRIST":
		return waCompanionReg.DeviceProps_AR_WRIST.Enum()
	case "AR_DEVICE":
		return waCompanionReg.DeviceProps_AR_DEVICE.Enum()
	case "UWP":
		return waCompanionReg.DeviceProps_UWP.Enum()
	case "VR":
		return waCompanionReg.DeviceProps_VR.Enum()
	default:
		log.Warn().Str("platformType", platformType).Msg("Unknown platform type, defaulting to DESKTOP")
		return waCompanionReg.DeviceProps_DESKTOP.Enum()
	}
}

// webhookTLSConfig returns the TLS settings for webhook deliveries. Without
// verification (the default, kept for backward compatibility) anyone on the
// network path can impersonate the receiver and read or alter every event.
func webhookTLSConfig(verify bool) *tls.Config {
	if verify {
		return &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &tls.Config{InsecureSkipVerify: true}
}

func (s *server) startClient(userID string, textjid string, token string, kill chan bool) {
	// Release the reservation on every exit, including failed connection setup.
	defer deleteKillChannel(userID, kill)
	ctx, cancel := sessionContext(kill)
	defer cancel()
	log.Info().Str("userid", userID).Str("jid", textjid).Msg("Starting websocket connection to Whatsapp")

	// Connection retry constants
	const maxConnectionRetries = 3
	const connectionRetryBaseWait = 5 * time.Second

	deviceStore, err := s.resolveDeviceStore(ctx, userID)
	if err != nil {
		log.Error().Err(err).Str("user_id", userID).Msg("Cannot resolve session device; refusing to select another device")
		return
	}
	applyContactPrivacy(deviceStore, contactStoreSkipped())
	s.syncUserJID(userID, token, textjid, canonicalStoreJID(deviceStore))

	clientLog := waLog.Stdout("Client", *waDebug, *colorOutput)

	// Create the client with initialized deviceStore
	var client *whatsmeow.Client
	if *waDebug != "" {
		client = whatsmeow.NewClient(deviceStore, clientLog)
	} else {
		client = whatsmeow.NewClient(deviceStore, nil)
	}
	// Stop all connection work and clean up before making the slot releasable,
	// including on QR setup errors and exhausted connection retries.
	defer func() {
		cancel()
		client.Disconnect()
		currentToken := token
		if live := clientManager.GetMyClient(userID); live != nil {
			currentToken = live.getToken()
		}
		clientManager.DeleteWhatsmeowClient(userID)
		clientManager.DeleteMyClient(userID)
		clientManager.DeleteHTTPClient(userID)
		deletePendingPasskeyForClient(userID, client)
		// Temporary connection failures must not disable startup reconnects.
		// Explicit disconnects and logouts update connected separately.
		if err := s.clearSessionQRCode(userID); err != nil {
			log.Error().Err(err).Msg("failed to clear QR code on session shutdown")
		} else {
			updateCachedQRCode(currentToken, userID, "")
		}
	}()

	mycli := MyClient{
		WAClient:       client,
		eventHandlerID: 1,
		userID:         userID,
		token:          token,
		db:             s.db,
		s:              s,
	}
	// Install the history source before publishing the client to other goroutines.
	mycli.initHistorySource(deviceStore)
	clientManager.SetWhatsmeowClient(userID, client)
	s.configureHistorySyncClient(client, userID)
	mycli.appStateRecovery = newAppStateRecovery(userID, client)
	if err := s.registerLiveClient(ctx, &mycli); err != nil {
		log.Error().Err(err).Str("userID", userID).Msg("Cannot register live session")
		return
	}
	mycli.eventHandlerID = mycli.WAClient.AddEventHandler(mycli.myEventHandler)

	// Webhook HTTP client for outgoing webhook deliveries.
	webhookClient := resty.New()
	webhookClient.SetRedirectPolicy(resty.FlexibleRedirectPolicy(15))
	if *waDebug == "DEBUG" {
		webhookClient.SetDebug(true)
	}
	webhookClient.SetTimeout(30 * time.Second)
	webhookClient.SetTLSClientConfig(webhookTLSConfig(*webhookVerifyTLS))
	webhookClient.OnError(func(req *resty.Request, err error) {
		if v, ok := err.(*resty.ResponseError); ok {
			// v.Response contains the last response from the server
			// v.Err contains the original error
			log.Debug().Str("response", v.Response.String()).Msg("resty error")
			log.Error().Err(v.Err).Msg("resty error")
		}
	})

	var proxyURL string
	webhookUseProxy := *globalWebhookUseProxy
	err = s.db.QueryRow(
		"SELECT COALESCE(proxy_url, ''), COALESCE(webhook_use_proxy, true) FROM users WHERE id=$1",
		userID,
	).Scan(&proxyURL, &webhookUseProxy)
	if err != nil && err != sql.ErrNoRows {
		log.Error().Err(err).Str("user_id", userID).Msg("Failed to query proxy settings from database")
	}
	if err == nil && proxyURL != "" {
		parsed, perr := url.Parse(proxyURL)
		if perr != nil {
			log.Warn().Str("userid", userID).Msg("Invalid proxy URL, skipping proxy setup")
		} else {
			log.Info().Str("userid", userID).Bool("webhook_use_proxy", webhookUseProxy).Msg("Configuring proxy")

			if parsed.Scheme == "socks5" || parsed.Scheme == "socks5h" {
				dialer, derr := proxy.FromURL(parsed, &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
				if derr != nil {
					log.Warn().Str("userid", userID).Msg("Failed to build SOCKS proxy dialer, skipping proxy setup")
				} else {
					client.SetSOCKSProxy(dialer, whatsmeow.SetProxyOptions{})
					log.Info().Msg("SOCKS proxy configured for WhatsApp connection")
				}
			} else {
				client.SetProxyAddress(parsed.String(), whatsmeow.SetProxyOptions{})
				log.Info().Msg("HTTP/HTTPS proxy configured for WhatsApp connection")
			}

			if webhookUseProxy {
				webhookClient.SetProxy(proxyURL)
				log.Info().Msg("Proxy configured for webhook delivery client")
			} else {
				log.Info().Msg("Webhook delivery client bypassing proxy")
			}
		}
	}
	clientManager.SetHTTPClient(userID, webhookClient)

	// Initialize S3 client if configured (needed when user reconnects after container restart - connectOnStartup only runs for connected=1)
	GetS3Manager().EnsureClientFromDB(userID)

	if client.Store.ID == nil {
		// No ID stored, new login
		qrChan, err := client.GetQRChannel(ctx)
		if err != nil {
			// This error means that we're already logged in, so ignore it.
			if !errors.Is(err, whatsmeow.ErrQRStoreContainsID) {
				log.Error().Err(err).Msg("Failed to get QR channel")
				return
			}
		} else {
			err = client.ConnectContext(ctx) // Must connect to generate QR code
			if err != nil {
				log.Error().Err(err).Msg("Failed to connect client")
				return
			}

			paired := false

			for {
				evt, ok := receiveSessionQR(ctx, qrChan)
				if !ok {
					if ctx.Err() != nil {
						return
					}
					break
				}
				if evt.Event == "code" {
					// Display QR code in terminal (useful for testing/developing)
					// Skip in stdio mode to avoid breaking JSON-RPC
					if *logType != "json" && s.mode != Stdio {
						qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
						fmt.Println("QR code:\n", evt.Code)
					}
					// Store encoded/embeded base64 QR on database for retrieval with the /qr endpoint
					image, _ := qrcode.Encode(evt.Code, qrcode.Medium, 256)
					base64qrcode := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
					sqlStmt := `UPDATE users SET qrcode=$1 WHERE id=$2`
					_, err := s.db.Exec(sqlStmt, base64qrcode, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else if updateCachedQRCode(mycli.getToken(), userID, base64qrcode) {
						log.Info().Msg("update cache userinfo with qr code")
					}

					//send QR code with webhook
					postmap := make(map[string]interface{})
					postmap["event"] = evt.Event
					postmap["qrCodeBase64"] = base64qrcode
					postmap["type"] = "QR"

					sendEventWithWebHook(&mycli, postmap, "")

				} else if evt.Event == "timeout" {
					// Clear QR code from DB on timeout
					// Send webhook notifying QR timeout before cleanup
					postmap := make(map[string]interface{})
					postmap["event"] = evt.Event
					postmap["type"] = "QRTimeout"
					sendEventWithWebHook(&mycli, postmap, "")

					sqlStmt := `UPDATE users SET qrcode='' WHERE id=$1`
					_, err := s.db.Exec(sqlStmt, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						updateCachedQRCode(mycli.getToken(), userID, "")
					}
					log.Warn().Msg("QR timeout killing channel")
					signalKill(userID)
				} else if evt.Event == "success" {
					paired = true
					deletePendingPasskeyForClient(userID, client)
					log.Info().Msg("QR pairing ok!")
					// Clear QR code after pairing
					sqlStmt := `UPDATE users SET qrcode='', connected=1 WHERE id=$1`
					_, err := s.db.Exec(sqlStmt, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						updateCachedQRCode(mycli.getToken(), userID, "")
					}
				} else if evt.Event == "passkey-request" || evt.Event == "passkey-confirmation" {
					// Handled once in myEventHandler to avoid duplicate webhooks and state races.
					// whatsmeow's GetQRChannel already auto-confirms when SkipHandoffUX is true.
					log.Debug().Str("event", evt.Event).Msg("Passkey QR channel event received")
				} else if evt.Event == "error" {
					log.Error().Str("event", evt.Event).Interface("error", evt.Error).Msg("QR channel error")
					postmap := make(map[string]interface{})
					postmap["event"] = "error"
					postmap["type"] = "PairError"
					if evt.Error != nil {
						postmap["error"] = evt.Error.Error()
					}
					sendEventWithWebHook(&mycli, postmap, "")
				} else {
					log.Info().Str("event", evt.Event).Msg("Login event")
				}
			}

			// The QR channel closed. Whatsmeow closes it on every final event,
			// but only a QR timeout signals the kill channel above. After a
			// pairing error (or another final event without a login), this
			// goroutine would otherwise wait on ctx forever with a dead socket,
			// and every later /session/connect gets errSessionActive until an
			// explicit disconnect or a restart.
			if qrPairingFailed(paired, client) {
				log.Warn().Str("userid", userID).Msg("QR pairing ended without login, stopping session")
				return
			}
		}

	} else {
		// Already logged in, just connect
		log.Info().Msg("Already logged in, just connect")

		lastErr := connectSessionWithRetry(ctx, client.ConnectContext, maxConnectionRetries, connectionRetryBaseWait)
		if ctx.Err() != nil {
			return
		}

		if lastErr != nil {
			log.Error().
				Err(lastErr).
				Str("userid", userID).
				Int("attempts", maxConnectionRetries).
				Msg("Failed to connect to WhatsApp after all retry attempts")

			// Use the existing mycli instance from outer scope
			postmap := make(map[string]interface{})
			postmap["event"] = "ConnectFailure"
			postmap["error"] = lastErr.Error()
			postmap["type"] = "ConnectFailure"
			postmap["attempts"] = maxConnectionRetries
			postmap["reason"] = "Failed to connect after retry attempts"
			sendEventWithWebHook(&mycli, postmap, "")

			return
		}
	}

	// The context watches this goroutine's own kill channel. Keep ownership
	// through temporary disconnections until an explicit shutdown arrives.
	if *socketRecoveryEnabled && client.Store.ID != nil {
		recovery := newSocketRecovery(ctx, cancel, client)
		if clientManager.registerSocketRecovery(userID, recovery) {
			defer clientManager.removeSocketRecovery(userID, recovery)
			recovery.run(userID, socketRecoveryGrace)
		}
	}
	<-ctx.Done()
	log.Info().Str("userid", userID).Msg("Received kill signal")
}

// updateCachedQRCode updates only the Qrcode field on the latest cached
// userinfo entry for token so QR refreshes, timeouts, and pairing completion do
// not overwrite concurrent updates (such as Jid from PairSuccess or Webhook/Events).
func updateCachedQRCode(token, userID, qrCode string) bool {
	return updateOwnedUserInfo(token, userID, map[string]string{"Qrcode": qrCode})
}

func (mycli *MyClient) sendAutomaticPresence() {
	err := mycli.WAClient.SendPresence(context.Background(), automaticPresence)
	if err != nil {
		log.Warn().Err(err).Str("presence", string(automaticPresence)).Msg("Failed to send automatic presence")
	} else {
		log.Info().Str("presence", string(automaticPresence)).Msg("Set automatic presence")
	}
}

func (mycli *MyClient) myEventHandler(rawEvt interface{}) {
	if groupEventsIgnored() && shouldDropGroupEvent(rawEvt) {
		return
	}

	txtid := mycli.userID
	postmap := make(map[string]interface{})
	postmap["event"] = rawEvt
	defer func() {
		if media, ok := postmap["base64"].(*mediaFile); ok {
			media.Close()
		}
	}()
	dowebhook := 0
	path := ""

	switch evt := rawEvt.(type) {
	case *events.AppStateSyncComplete:
		if mycli.appStateRecovery != nil {
			mycli.appStateRecovery.completed(evt)
		}
		if len(mycli.WAClient.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
			mycli.sendAutomaticPresence()
		}
	case *events.AppStateSyncError:
		if mycli.appStateRecovery == nil {
			log.Warn().Str("userID", txtid).Str("collection", string(evt.Name)).Bool("fullSync", evt.FullSync).Err(evt.Error).Msg("App state sync failed")
			break
		}
		recovery, ctx := mycli.appStateRecovery, mycli.WAClient.BackgroundEventCtx
		safeGo("appstate-recovery", func() { recovery.handleError(ctx, evt, time.Now()) })
	case *events.Connected, *events.PushNameSetting:
		postmap["type"] = "Connected"
		dowebhook = 1
		if len(mycli.WAClient.Store.PushName) == 0 {
			break
		}
		// Announce the push name with the configured presence when connecting and
		// when the push name changes.
		mycli.sendAutomaticPresence()
		sqlStmt := `UPDATE users SET connected=1 WHERE id=$1`
		_, err := mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}
		if mycli.WAClient.Store != nil && mycli.WAClient.Store.ID != nil {
			connectedJID := mycli.WAClient.Store.ID.ToNonAD().String()
			query := mycli.db.Rebind(`UPDATE users SET jid=?, device_jid=? WHERE id=?`)
			if _, err := mycli.db.Exec(query, connectedJID, mycli.WAClient.Store.ID.String(), mycli.userID); err != nil {
				log.Warn().Err(err).Str("user_id", mycli.userID).Msg("Failed to persist JID on connect")
			} else {
				updateOwnedUserInfo(mycli.getToken(), mycli.userID, map[string]string{"Jid": connectedJID})
			}
		}
	case *events.PairSuccess:
		mycli.observedPhones.clear()
		log.Info().Str("userid", mycli.userID).Str("ID", evt.ID.String()).Str("BusinessName", evt.BusinessName).Str("Platform", evt.Platform).Msg("QR Pair Success")
		jidStr := evt.ID.ToNonAD().String()
		if mycli.WAClient.Store != nil && mycli.WAClient.Store.ID != nil {
			jidStr = mycli.WAClient.Store.ID.ToNonAD().String()
		}
		// A fresh pairing is a new account state: timers learnt from the
		// previous linked account must not follow it.
		clearDisappearingChats(mycli.db, mycli.userID)
		sqlStmt := mycli.db.Rebind(`UPDATE users SET jid=?, device_jid=? WHERE id=?`)
		_, err := mycli.db.Exec(sqlStmt, jidStr, evt.ID.String(), mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}

		postmap["type"] = "PairSuccess"
		dowebhook = 1

		myuserinfo, found := mycli.currentUserInfo()
		if !found {
			log.Warn().Msg("No user info cached on pairing?")
		} else {
			txtid = myuserinfo.Get("Id")
			token := myuserinfo.Get("Token")
			updateOwnedUserInfo(token, mycli.userID, map[string]string{"Jid": jidStr})
			log.Info().Str("jid", jidStr).Str("userid", txtid).Msg("User information set")
		}

	case *events.StreamReplaced:
		postmap["type"] = "StreamReplaced"
		dowebhook = 1
		log.Info().Msg("Received StreamReplaced event")
	case *events.Message:
		mycli.observedPhones.observe(evt.Info.MessageSource)

		var s3Config struct {
			Enabled       string `db:"s3_enabled"`
			MediaDelivery string `db:"media_delivery"`
		}

		lastMessageCache.Set(mycli.userID, &evt.Info, cache.DefaultExpiration)
		if disappearing != nil {
			disappearing.learnFromMessage(mycli.userID, ownAccountJID(mycli.WAClient), evt.Info.Chat, lidAliasesFor(mycli.WAClient), evt.Message, evt.Info.Timestamp)
		}
		myuserinfo, found := mycli.currentUserInfo()
		if !found {
			err := mycli.db.Get(&s3Config, loadUserS3DeliverySQL, txtid)
			if err != nil {
				log.Error().Err(err).Msg("onMessage Failed to get S3 config from DB as it was not on cache")
				s3Config.Enabled = "false"
				s3Config.MediaDelivery = "base64"
			}
		} else {
			s3Config.Enabled = myuserinfo.Get("S3Enabled")
			s3Config.MediaDelivery = myuserinfo.Get("MediaDelivery")
		}

		// Lazy init S3 client if needed (handles reconnect-after-restart when connectOnStartup skipped this user)
		if s3Config.Enabled == "true" && (s3Config.MediaDelivery == "s3" || s3Config.MediaDelivery == "both") {
			ensureS3ClientForUser(txtid)
		}

		postmap["type"] = "Message"
		dowebhook = 1
		metaParts := []string{fmt.Sprintf("pushname: %s", evt.Info.PushName), fmt.Sprintf("timestamp: %s", evt.Info.Timestamp)}
		if evt.Info.Type != "" {
			metaParts = append(metaParts, fmt.Sprintf("type: %s", evt.Info.Type))
		}
		if evt.Info.Category != "" {
			metaParts = append(metaParts, fmt.Sprintf("category: %s", evt.Info.Category))
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "view once")
		}
		if evt.IsEphemeral {
			metaParts = append(metaParts, "ephemeral")
		}

		log.Debug().Str("id", evt.Info.ID).Str("source", evt.Info.SourceString()).Str("parts", strings.Join(metaParts, ", ")).Msg("Message Received")

		// If this is a poll vote, decrypt the E2E-encrypted payload so the
		// webhook can expose which options were selected. Votes arrive as
		// SHA-256 hashes of the option text; we match those back to the
		// plaintext options remembered at send time (see SendPoll in
		// handlers.go). If the session was restarted between send and vote
		// we cannot resolve plaintext; hashes are still emitted so the
		// consumer can perform matching itself if it has stored options.
		if evt.Message.GetPollUpdateMessage() != nil {
			pollMsgID := evt.Message.GetPollUpdateMessage().GetPollCreationMessageKey().GetID()

			pollVote, perr := mycli.WAClient.DecryptPollVote(context.Background(), evt)
			if perr != nil {
				log.Warn().Err(perr).Str("pollMsgID", pollMsgID).Msg("DecryptPollVote failed")
			}

			if perr == nil && pollVote != nil {
				hashes := pollVote.GetSelectedOptions()
				hashB64 := make([]string, 0, len(hashes))
				for _, h := range hashes {
					hashB64 = append(hashB64, base64.StdEncoding.EncodeToString(h))
				}

				selected := make([]string, 0, len(hashes))
				if stored := clientManager.GetPollOptions(mycli.userID, pollMsgID); len(stored) > 0 {
					optionsByHash := make(map[string]string, len(stored))
					for _, opt := range stored {
						sum := sha256.Sum256([]byte(opt))
						optionsByHash[string(sum[:])] = opt
					}
					for _, h := range hashes {
						if opt, found := optionsByHash[string(h)]; found {
							selected = append(selected, opt)
						}
					}
				}

				pollVote := map[string]interface{}{
					"pollCreationMsgID": pollMsgID,
					"selectedOptions":   selected,
					"selectedHashesB64": hashB64,
				}
				postmap["pollVote"] = pollVote

				// The same data as its own event, so a session that does not
				// subscribe to Message still learns the vote.
				sendEventWithWebHook(mycli, pollVoteEvent(&evt.Info, pollVote), "")
			}
		}

		if encMessage := evt.Message.GetSecretEncryptedMessage(); encMessage != nil {
			decrypted, derr := mycli.WAClient.DecryptSecretEncryptedMessage(context.Background(), evt)
			if derr != nil {
				log.Warn().
					Err(derr).
					Str("messageID", evt.Info.ID).
					Str("secretEncType", encMessage.GetSecretEncType().String()).
					Msg("DecryptSecretEncryptedMessage failed")
			} else if decrypted != nil {
				log.Info().
					Str("messageID", evt.Info.ID).
					Str("secretEncType", encMessage.GetSecretEncType().String()).
					Msg("Decrypted secretEncryptedMessage; swapping evt.Message")
				evt.Message = decrypted
			}
		}

		if !*skipMedia {

			isIncoming := !evt.Info.IsFromMe
			chatJID := evt.Info.Sender.String()
			if evt.Info.IsGroup {
				chatJID = evt.Info.Chat.String()
			}

			s3cfg := mediaS3Config{
				Enabled:       s3Config.Enabled,
				MediaDelivery: s3Config.MediaDelivery,
			}

			if img := evt.Message.GetImageMessage(); img != nil {
				mycli.processMedia(img, img.GetMimetype(), ".jpg",
					downloadTimeoutImage, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if audio := evt.Message.GetAudioMessage(); audio != nil {
				mycli.processMedia(audio, audio.GetMimetype(), ".ogg",
					downloadTimeoutAudio, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if doc := evt.Message.GetDocumentMessage(); doc != nil {
				ext := ".bin"
				if doc.FileName != nil {
					ext = filepath.Ext(*doc.FileName)
				}
				mycli.processMedia(doc, doc.GetMimetype(), ext,
					downloadTimeoutDocument, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if video := evt.Message.GetVideoMessage(); video != nil {
				mycli.processMedia(video, video.GetMimetype(), ".mp4",
					downloadTimeoutVideo, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if sticker := evt.Message.GetStickerMessage(); sticker != nil {
				mycli.processMedia(sticker, sticker.GetMimetype(), ".webp",
					downloadTimeoutSticker, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, map[string]interface{}{
						"isSticker":       true,
						"stickerAnimated": sticker.GetIsAnimated(),
					})
			}
		}

		// Save message to history regardless of skipMedia setting
		// Get user's history setting from cache
		var historyLimit int
		userinfo, found := mycli.currentUserInfo()
		if found {
			historyStr := userinfo.Get("History")
			historyLimit, _ = strconv.Atoi(historyStr)
		} else {
			log.Warn().Str("userID", mycli.userID).Msg("User info not found in cache, skipping history")
			historyLimit = 0
		}

		if historyLimit > 0 {
			messageType := "text"
			textContent := ""
			mediaLink := ""
			caption := ""
			replyToMessageID := ""

			// Check for delete messages first
			if protocolMsg := evt.Message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == waE2E.ProtocolMessage_REVOKE {
				messageType = "delete"
				if protocolMsg.GetKey() != nil {
					textContent = protocolMsg.GetKey().GetID() // Store the deleted message ID
				}
				log.Debug().Str("deletedMessageID", textContent).Str("messageID", evt.Info.ID).Msg("Delete message detected")
				// Check for message edits
			} else if edit, ok := historyEdit(evt.Message); ok {
				messageType = "edit"
				replyToMessageID = edit.target
				textContent = edit.text
				log.Debug().Str("editedMessageID", replyToMessageID).Str("messageID", evt.Info.ID).Msg("Edit message detected")
				// Check for reactions
			} else if reaction := evt.Message.GetReactionMessage(); reaction != nil {
				messageType = "reaction"
				replyToMessageID = reaction.GetKey().GetID()
				textContent = reaction.GetText() // This will be the emoji
			} else if img := evt.Message.GetImageMessage(); img != nil {
				messageType = "image"
				caption = img.GetCaption()
			} else if video := evt.Message.GetVideoMessage(); video != nil {
				messageType = "video"
				caption = video.GetCaption()
			} else if audio := evt.Message.GetAudioMessage(); audio != nil {
				messageType = "audio"
			} else if doc := evt.Message.GetDocumentMessage(); doc != nil {
				messageType = "document"
				caption = doc.GetCaption()
			} else if sticker := evt.Message.GetStickerMessage(); sticker != nil {
				messageType = "sticker"
			} else if contact := evt.Message.GetContactMessage(); contact != nil {
				messageType = "contact"
				textContent = contact.GetDisplayName()
			} else if location := evt.Message.GetLocationMessage(); location != nil {
				messageType = "location"
				textContent = location.GetName()
			}

			// Extract text content for other message types
			if messageType != "reaction" && messageType != "delete" && messageType != "edit" {
				if conv := evt.Message.GetConversation(); conv != "" {
					textContent = conv
				} else if ext := evt.Message.GetExtendedTextMessage(); ext != nil {
					textContent = ext.GetText()
					// Check if this is a reply to another message
					if contextInfo := ext.GetContextInfo(); contextInfo != nil && contextInfo.GetStanzaID() != "" {
						replyToMessageID = contextInfo.GetStanzaID()
					}
				} else if textContent == "" {
					textContent = caption
				}

				// Set default text content for media messages without captions
				if textContent == "" {
					switch messageType {
					case "image":
						textContent = ":image:"
					case "video":
						textContent = ":video:"
					case "audio":
						textContent = ":audio:"
					case "document":
						textContent = ":document:"
					case "sticker":
						textContent = ":sticker:"
					case "contact":
						if textContent == "" {
							textContent = ":contact:"
						}
					case "location":
						if textContent == "" {
							textContent = ":location:"
						}
					}
				}
			}

			if messageType == "text" {
				if kind, content := historySpecialMessage(evt.Message); kind != "" {
					messageType, textContent = kind, content
				}
			}

			// Check for replies in regular conversation messages too
			if messageType == "text" && replyToMessageID == "" {
				// For regular text messages, check if there's context info indicating a reply
				// This might be available in the message context
				if conv := evt.Message.GetConversation(); conv != "" {
					// Check if the message has reply context (this depends on WhatsApp message structure)
					// For now, we'll rely on ExtendedTextMessage for reply detection
				}
			}

			// Try to get media link from S3 data if available
			if s3Data, ok := postmap["s3"].(map[string]interface{}); ok {
				if url, ok := s3Data["url"].(string); ok {
					mediaLink = url
				}
			}

			// Only save if there's meaningful content (including delete messages)
			if textContent != "" || mediaLink != "" || (messageType != "text" && messageType != "reaction") || messageType == "delete" {
				evtJSON, err := json.Marshal(evt)
				if err != nil {
					log.Error().Err(err).Msg("Failed to marshal event to JSON")
					evtJSON = []byte("{}")
				}

				err = mycli.s.saveMessageToHistory(
					mycli.userID,
					evt.Info.Chat.String(),
					evt.Info.Sender.String(),
					evt.Info.ID,
					messageType,
					textContent,
					mediaLink,
					replyToMessageID,
					string(evtJSON),
					evt.Info.Timestamp,
				)
				if err != nil {
					log.Error().Err(err).Msg("Failed to save message to history")
				}
			} else {
				log.Debug().Str("messageType", messageType).Str("messageID", evt.Info.ID).Msg("Skipping empty message from history")
			}
		}

	case *events.Receipt:
		postmap["type"] = "ReadReceipt"
		dowebhook = 1
		//if evt.Type == events.ReceiptTypeRead || evt.Type == events.ReceiptTypeReadSelf {
		if evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf {
			log.Debug().Strs("id", evt.MessageIDs).Str("source", evt.SourceString()).Str("timestamp", fmt.Sprintf("%v", evt.Timestamp)).Msg("Message was read")
			//if evt.Type == events.ReceiptTypeRead {
			if evt.Type == types.ReceiptTypeRead {
				postmap["state"] = "Read"
			} else {
				postmap["state"] = "ReadSelf"
			}
			//} else if evt.Type == events.ReceiptTypeDelivered {
		} else if evt.Type == types.ReceiptTypeDelivered {
			postmap["state"] = "Delivered"
			log.Debug().Str("id", evt.MessageIDs[0]).Str("source", evt.SourceString()).Str("timestamp", fmt.Sprintf("%v", evt.Timestamp)).Msg("Message delivered")
		} else {
			// Discard webhooks for inactive or other delivery types
			return
		}
	case *events.Presence:
		postmap["type"] = "Presence"
		dowebhook = 1
		postmap["from"] = evt.From.String()
		if evt.Unavailable {
			postmap["state"] = "offline"
			if evt.LastSeen.IsZero() {
				log.Info().Str("from", evt.From.String()).Msg("User is now offline")
			} else {
				postmap["last_seen"] = evt.LastSeen.Unix()
				log.Info().Str("from", evt.From.String()).Str("lastSeen", fmt.Sprintf("%v", evt.LastSeen)).Msg("User is now offline")
			}
		} else {
			postmap["state"] = "online"
			log.Info().Str("from", evt.From.String()).Msg("User is now online")
		}
	case *events.HistorySync:
		postmap["type"] = "HistorySync"
		dowebhook = 1

		// Use one immutable snapshot for both workers. Device.Delete can
		// clear ID and replace Contacts even during event dispatch.
		var source historySyncSource
		if current := mycli.historySource.Load(); current != nil {
			source = *current
		}
		if timers := disappearing; timers != nil && evt.Data != nil && source.owner != "" {
			safeGo("disappearing-history-sync", func() {
				timers.learnFromHistorySync(mycli.userID, source.owner, source.aliases, evt.Data)
			})
		}

		if evt.Data != nil && evt.Data.Conversations != nil {
			accountOwnerJID, contactsStore := source.owner, source.contacts
			safeGo("history-sync-save", func() {

				// Local retention does not control HistorySync webhook delivery.
				// Avoid processing disabled/deleted users; each insert rechecks the
				// setting transactionally in case it changes during this batch.
				var limit int
				err := mycli.db.Get(&limit, mycli.db.Rebind("SELECT COALESCE(history, 0) FROM users WHERE id=?"), mycli.userID)
				if err != nil {
					if err != sql.ErrNoRows {
						log.Error().Err(err).Str("userID", mycli.userID).Msg("Failed to read HistorySync retention setting")
					}
					return
				}
				if limit <= 0 {
					return
				}

				savedCount := 0
				for _, conv := range evt.Data.Conversations {
					if conv == nil || conv.ID == nil || conv.Messages == nil {
						continue
					}

					chatJID, err := types.ParseJID(*conv.ID)
					if err != nil {
						log.Warn().Err(err).Str("convID", *conv.ID).Msg("Failed to parse conversation JID in HistorySync")
						continue
					}

					for _, msg := range conv.Messages {
						if msg == nil || msg.Message == nil {
							continue
						}

						// Extract message data
						messageKey := msg.Message.GetKey()
						if messageKey == nil {
							continue
						}

						messageID := messageKey.GetID()
						if messageID == "" {
							continue
						}

						// Determine sender - never use "me", always use actual JID
						// Use GetFromMe() from MessageKey to determine if message is from account owner
						// This is more reliable than checking GetParticipant()
						isFromMe := messageKey.GetFromMe()
						var senderJID string

						if isFromMe {
							// Message from account owner
							senderJID = accountOwnerJID
							if senderJID == "" {
								// Fallback: use "me" if account owner JID is not available
								senderJID = "me"
								log.Warn().Str("messageID", messageID).Msg("accountOwnerJID is not available for a message from me, using 'me' as senderJID")
							}
						} else {
							// Message from someone else
							participantJID := messageKey.GetParticipant()
							if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
								// Group message: use participant JID
								senderJID = participantJID
								if senderJID == "" {
									// HistorySync may put the sender on WebMessageInfo instead of MessageKey.
									senderJID = msg.Message.GetParticipant()
								}
							} else {
								// Direct message: sender is the chat itself (chat_jid)
								senderJID = chatJID.String()
							}
						}

						// If senderJID is still empty, skip this message
						if senderJID == "" {
							// Say which chat and kind of entry this is (a system notice has a stub type, a message has
							// content) so the skipped entries can be told apart from messages that lost their sender.
							log.Warn().
								Str("userID", mycli.userID).
								Str("messageID", messageID).
								Str("chatJID", chatJID.String()).
								Str("stubType", msg.Message.GetMessageStubType().String()).
								Bool("hasContent", msg.Message.GetMessage() != nil).
								Bool("isGroupHistoryMessage", msg.Message.GetIsGroupHistoryMessage()).
								Msg("Cannot determine sender JID, skipping message")
							continue
						}

						// Get message content
						message := msg.Message.GetMessage()
						if message == nil {
							continue
						}

						// Extract message type and content
						messageType := "unknown"
						textContent := ""
						mediaLink := ""
						quotedMessageID := ""

						edit, isEdit := historyEdit(message)
						if isEdit {
							messageType = "edit"
							textContent = edit.text
							quotedMessageID = edit.target
						} else if message.GetConversation() != "" {
							messageType = "text"
							textContent = message.GetConversation()
						} else if ext := message.GetExtendedTextMessage(); ext != nil {
							messageType = "text"
							textContent = ext.GetText()
							if contextInfo := ext.GetContextInfo(); contextInfo != nil {
								quotedMessageID = contextInfo.GetStanzaID()
							}
						} else if img := message.GetImageMessage(); img != nil {
							messageType = "image"
							textContent = img.GetCaption()
						} else if vid := message.GetVideoMessage(); vid != nil {
							messageType = "video"
							textContent = vid.GetCaption()
						} else if audio := message.GetAudioMessage(); audio != nil {
							messageType = "audio"
						} else if doc := message.GetDocumentMessage(); doc != nil {
							messageType = "document"
							textContent = doc.GetCaption()
						} else if sticker := message.GetStickerMessage(); sticker != nil {
							messageType = "sticker"
						} else if location := message.GetLocationMessage(); location != nil {
							messageType = "location"
							textContent = location.GetName()
						} else if contact := message.GetContactMessage(); contact != nil {
							messageType = "contact"
							textContent = contact.GetDisplayName()
						} else if buttons := message.GetButtonsResponseMessage(); buttons != nil {
							messageType = "buttons_response"
							textContent = buttons.GetSelectedButtonID()
						} else if list := message.GetListResponseMessage(); list != nil {
							messageType = "list_response"
							textContent = list.GetSingleSelectReply().GetSelectedRowID()
						} else if reaction := message.GetReactionMessage(); reaction != nil {
							messageType = "reaction"
							textContent = reaction.GetText()
							if key := reaction.GetKey(); key != nil {
								quotedMessageID = key.GetID()
							}
						}

						if messageType == "unknown" {
							if kind, content := historySpecialMessage(message); kind != "" {
								messageType, textContent = kind, content
							}
						}

						// Set default text for media messages without captions
						if textContent == "" && messageType != "text" && messageType != "reaction" && messageType != "delete" {
							switch messageType {
							case "image":
								textContent = ":image:"
							case "video":
								textContent = ":video:"
							case "audio":
								textContent = ":audio:"
							case "document":
								textContent = ":document:"
							case "sticker":
								textContent = ":sticker:"
							case "contact":
								textContent = ":contact:"
							case "location":
								textContent = ":location:"
							}
						}

						// Get message timestamp
						msgTimestamp := time.Now()
						// sentAt stays zero (stored as NULL) when the sync didn't include a send time,
						// rather than recording the sync time as the send time.
						var sentAt time.Time
						if timestamp := msg.Message.GetMessageTimestamp(); timestamp > 0 {
							msgTimestamp = time.Unix(int64(timestamp), 0)
							sentAt = msgTimestamp
						}

						// Parse sender JID for MessageInfo
						var senderJIDForInfo types.JID
						if isFromMe {
							if accountOwnerJID != "" {
								var pErr error
								senderJIDForInfo, pErr = types.ParseJID(accountOwnerJID)
								if pErr != nil {
									log.Warn().Err(pErr).Str("accountOwnerJID", accountOwnerJID).Msg("Failed to parse account owner JID in HistorySync")
								}
							}
						} else {
							if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
								// Group: use participant JID
								participant := senderJID
								if participant != "" {
									var pErr error
									senderJIDForInfo, pErr = types.ParseJID(participant)
									if pErr != nil {
										log.Warn().Err(pErr).Str("participantJID", participant).Msg("Failed to parse participant JID in HistorySync")
									}
								}
							} else {
								// Direct message: sender is the chat
								senderJIDForInfo = chatJID
							}
						}

						// Try to get PushName from store if available
						pushName := ""
						if !isFromMe && senderJIDForInfo.User != "" && contactsStore != nil {
							if contact, err := contactsStore.GetContact(context.Background(), senderJIDForInfo); err == nil {
								pushName = contact.PushName
							}
						}

						// Create MessageInfo structure matching events.Message format
						messageInfo := types.MessageInfo{
							MessageSource: types.MessageSource{
								Chat:     chatJID,
								Sender:   senderJIDForInfo,
								IsFromMe: isFromMe,
								IsGroup:  chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer,
							},
							ID:        messageID,
							Timestamp: msgTimestamp,
							Type:      messageType,
							PushName:  pushName,
						}

						// Create events.Message-like structure for datajson
						// This matches the format used in regular message events
						// RawMessage should be the full waE2E.Message structure
						messageEvent := map[string]interface{}{
							"Info":                  messageInfo,
							"Message":               message,
							"IsEphemeral":           false,
							"IsViewOnce":            false,
							"IsViewOnceV2":          false,
							"IsViewOnceV2Extension": false,
							"IsDocumentWithCaption": false,
							"IsLottieSticker":       false,
							"IsBotInvoke":           false,
							"IsEdit":                isEdit,
							"SourceWebMsg":          nil,
							"UnavailableRequestID":  "",
							"RetryCount":            0,
							"NewsletterMeta":        nil,
							"RawMessage":            msg.Message,
						}

						// Serialize to JSON for datajson field
						evtJSON, err := json.Marshal(messageEvent)
						if err != nil {
							log.Error().Err(err).Msg("Failed to marshal HistorySync message event to JSON")
							evtJSON = []byte("{}")
						}

						// Save message to history
						// Only save if there's meaningful content
						if textContent != "" || mediaLink != "" || (messageType != "text" && messageType != "reaction") {
							err = mycli.s.saveMessageToHistory(
								mycli.userID,
								chatJID.String(),
								senderJID,
								messageID,
								messageType,
								textContent,
								mediaLink,
								quotedMessageID,
								string(evtJSON),
								sentAt,
							)
							if err != nil {
								log.Error().Err(err).
									Str("userID", mycli.userID).
									Str("chatJID", chatJID.String()).
									Str("messageID", messageID).
									Msg("Failed to save HistorySync message to history")
							} else {
								savedCount++
							}
						}
					}
				}

				if savedCount > 0 {
					log.Info().
						Str("userID", mycli.userID).
						Int("savedCount", savedCount).
						Msg("Saved HistorySync messages to message_history")
				}
			})
		}

	case *events.AppState:
		log.Info().Str("index", fmt.Sprintf("%+v", evt.Index)).Str("actionValue", fmt.Sprintf("%+v", evt.SyncActionValue)).Msg("App state event received")
	case *events.LoggedOut:
		mycli.observedPhones.clear()
		postmap["type"] = "LoggedOut"
		dowebhook = 1
		log.Info().Str("reason", evt.Reason.String()).Msg("Logged out")
		clearDisappearingChats(mycli.db, mycli.userID)
		defer func() {
			// Use a non-blocking send to prevent a deadlock if the receiver has already terminated.
			signalKill(mycli.userID)
		}()
		sqlStmt := `UPDATE users SET connected=0 WHERE id=$1`
		_, err := mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := mycli.s.deleteSessionDevice(cleanupCtx, mycli.userID); err != nil {
			log.Error().Err(err).Str("user_id", mycli.userID).Msg("Failed to remove logged-out device store")
		}
		cleanupCancel()
	case *events.ChatPresence:
		postmap["type"] = "ChatPresence"
		dowebhook = 1
		log.Debug().Str("state", fmt.Sprintf("%s", evt.State)).Str("media", fmt.Sprintf("%s", evt.Media)).Str("chat", evt.MessageSource.Chat.String()).Str("sender", evt.MessageSource.Sender.String()).Msg("Chat Presence received")
	case *events.LabelEdit:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "LabelEdit"
		dowebhook = 1
	case *events.LabelAssociationChat:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "LabelAssociationChat"
		dowebhook = 1
	case *events.LabelAssociationMessage:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "LabelAssociationMessage"
		dowebhook = 1
	case *events.CallReject:
		postmap["type"] = "CallReject"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call reject")
	case *events.CallOffer:
		postmap["type"] = "CallOffer"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer")
	case *events.CallAccept:
		postmap["type"] = "CallAccept"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call accept")
	case *events.CallTerminate:
		postmap["type"] = "CallTerminate"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call terminate")
	case *events.CallOfferNotice:
		postmap["type"] = "CallOfferNotice"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer notice")
	case *events.CallRelayLatency:
		postmap["type"] = "CallRelayLatency"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call relay latency")
	case *events.Disconnected:
		postmap["type"] = "Disconnected"
		dowebhook = 1
		log.Info().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Disconnected from Whatsapp")
	case *events.ConnectFailure:
		postmap["type"] = "ConnectFailure"
		dowebhook = 1
		log.Error().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Failed to connect to Whatsapp")
	case *events.UndecryptableMessage:
		postmap["type"] = "UndecryptableMessage"
		dowebhook = 1
		log.Warn().Str("info", evt.Info.SourceString()).Msg("Undecryptable message received")
	case *events.MediaRetry:
		postmap["type"] = "MediaRetry"
		dowebhook = 1
		log.Info().Str("messageID", evt.MessageID).Msg("Media retry event")
	case *events.GroupInfo:
		postmap["type"] = "GroupInfo"
		if disappearing != nil {
			disappearing.learnFromGroupInfo(mycli.userID, ownAccountJID(mycli.WAClient), evt)
		}
		if changes := groupParticipantChanges(evt); len(changes) > 0 {
			postmap["groupParticipants"] = changes
		}
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Group info updated")
	case *events.JoinedGroup:
		postmap["type"] = "JoinedGroup"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Joined group")
	case *events.Archive:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "Archive"
		dowebhook = 1
	case *events.Pin:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "Pin"
		dowebhook = 1
	case *events.Mute:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "Mute"
		dowebhook = 1
	case *events.Star:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "Star"
		dowebhook = 1
	case *events.DeleteChat:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "DeleteChat"
		dowebhook = 1
	case *events.ClearChat:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "ClearChat"
		dowebhook = 1
	case *events.MarkChatAsRead:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "MarkChatAsRead"
		dowebhook = 1
	case *events.DeleteForMe:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "DeleteForMe"
		dowebhook = 1
	case *events.Contact:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "Contact"
		dowebhook = 1
	case *events.PushName:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "PushName"
		dowebhook = 1
	case *events.BusinessName:
		if appStateFromFullSync(evt) {
			break
		}
		postmap["type"] = "BusinessName"
		dowebhook = 1
	case *events.Picture:
		postmap["type"] = "Picture"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Picture updated")
	case *events.BlocklistChange:
		postmap["type"] = "BlocklistChange"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Blocklist changed")
	case *events.Blocklist:
		postmap["type"] = "Blocklist"
		dowebhook = 1
		log.Info().Msg("Blocklist received")
	case *events.KeepAliveRestored:
		postmap["type"] = "KeepAliveRestored"
		dowebhook = 1
		log.Info().Msg("Keep alive restored")
	case *events.KeepAliveTimeout:
		postmap["type"] = "KeepAliveTimeout"
		dowebhook = 1
		log.Warn().Msg("Keep alive timeout")
	case *events.ClientOutdated:
		postmap["type"] = "ClientOutdated"
		dowebhook = 1
		log.Warn().Msg("Client outdated")
	case *events.TemporaryBan:
		postmap["type"] = "TemporaryBan"
		dowebhook = 1
		log.Info().Msg("Temporary ban")
	case *events.StreamError:
		postmap["type"] = "StreamError"
		dowebhook = 1
		log.Error().Str("code", evt.Code).Msg("Stream error")
	case *events.PairError:
		postmap["type"] = "PairError"
		dowebhook = 1
		log.Error().Msg("Pair error")
	case *events.PrivacySettings:
		postmap["type"] = "PrivacySettings"
		dowebhook = 1
		log.Info().Msg("Privacy settings updated")
	case *events.UserAbout:
		postmap["type"] = "UserAbout"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("User about updated")
	case *events.OfflineSyncCompleted:
		postmap["type"] = "OfflineSyncCompleted"
		dowebhook = 1
		log.Info().Msg("Offline sync completed")
	case *events.OfflineSyncPreview:
		postmap["type"] = "OfflineSyncPreview"
		dowebhook = 1
		log.Info().Msg("Offline sync preview")
	case *events.IdentityChange:
		postmap["type"] = "IdentityChange"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Identity changed")
	case *events.NewsletterJoin:
		postmap["type"] = "NewsletterJoin"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter joined")
	case *events.NewsletterLeave:
		postmap["type"] = "NewsletterLeave"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter left")
	case *events.NewsletterMuteChange:
		postmap["type"] = "NewsletterMuteChange"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter mute changed")
	case *events.NewsletterLiveUpdate:
		postmap["type"] = "NewsletterLiveUpdate"
		dowebhook = 1
		log.Info().Msg("Newsletter live update")
	case *events.FBMessage:
		postmap["type"] = "FBMessage"
		dowebhook = 1
		log.Debug().Str("info", evt.Info.SourceString()).Msg("Facebook message received")
	case *events.PairPasskeyRequest:
		storePendingPasskey(mycli.userID, &PendingPasskeyState{
			Request: evt,
			Client:  mycli.WAClient,
		})
		postmap["type"] = "PasskeyRequest"
		postmap["publicKey"] = evt.PublicKey
		dowebhook = 1
		log.Info().Msg("Passkey request received")
	case *events.PairPasskeyConfirmation:
		if evt.SkipHandoffUX {
			// whatsmeow's GetQRChannel automatically confirms when SkipHandoffUX is true.
			deletePendingPasskeyForClient(mycli.userID, mycli.WAClient)
			log.Info().Msg("Passkey confirmation: SkipHandoffUX=true, handled automatically by whatsmeow")
			return
		}
		storePendingPasskey(mycli.userID, &PendingPasskeyState{
			Confirmation: evt,
			Client:       mycli.WAClient,
		})
		postmap["type"] = "PasskeyConfirmation"
		postmap["code"] = evt.Code
		postmap["skipHandoffUX"] = evt.SkipHandoffUX
		dowebhook = 1
		log.Info().Bool("skipHandoffUX", evt.SkipHandoffUX).Msg("Passkey confirmation received")
	case *events.PairPasskeyError:
		if !evt.Continuation {
			deletePendingPasskeyForClient(mycli.userID, mycli.WAClient)
		}
		postmap["type"] = "PairPasskeyError"
		if evt.Error != nil {
			postmap["error"] = evt.Error.Error()
		}
		postmap["continuation"] = evt.Continuation
		dowebhook = 1
		log.Warn().Err(evt.Error).Bool("continuation", evt.Continuation).Msg("Passkey pairing error")
	case *events.NotifyAccountReachoutTimelock:
		postmap["type"] = "AccountReachoutTimelock"
		dowebhook = 1
		log.Warn().
			Str("enforcementType", evt.EnforcementType).
			Bool("isActive", evt.IsActive).
			Msg("Account reachout timelock notification received")
	default:
		// Unhandled events may contain personal data. Keep the diagnostic
		// limited to the type, including for newly introduced event types.
		log.Warn().Str("event", fmt.Sprintf("%T", evt)).Msg("Unhandled event")
	}

	if dowebhook == 1 {
		sendEventWithWebHook(mycli, postmap, path)
	}
}
