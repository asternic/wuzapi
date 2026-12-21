package main

import (
	"encoding/json"
	"os"
	"sync"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"github.com/rs/zerolog/log"
)

var (
	rabbitConn    *amqp091.Connection
	rabbitChannel *amqp091.Channel
	rabbitEnabled bool
	rabbitOnce    sync.Once
	rabbitQueue   string

	// rabbitMu guards rabbitConn/rabbitChannel/rabbitEnabled and serializes every
	// use of the shared channel. An amqp091.Channel must not be used from several
	// goroutines at once: Channel.Publish holds the channel's internal mutex while
	// it writes the method + header + body frames, but Channel.QueueDeclare does
	// not take that mutex at all. Events are published concurrently (one goroutine
	// per client event, plus the send-message handler) and every publish declares
	// the queue first, so a Queue.Declare frame can be written in the middle of
	// another goroutine's content frames. The broker then closes the whole
	// connection with "unexpected_frame: expected content body, got non content
	// body frame instead" and every event still in flight is lost.
	rabbitMu     sync.Mutex
	rabbitStopCh chan struct{}
)

const (
	maxRetries             = 10
	retryInterval          = 3 * time.Second
	rabbitMaxRetryInterval = 60 * time.Second
)

type rabbitConnLike interface {
	NotifyClose(chan *amqp091.Error) chan *amqp091.Error
	IsClosed() bool
	Close() error
}

type rabbitChanLike interface {
	NotifyClose(chan *amqp091.Error) chan *amqp091.Error
	IsClosed() bool
	Close() error
}

type rabbitSession struct {
	conn      rabbitConnLike
	channel   rabbitChanLike
	connClose chan *amqp091.Error
	chanClose chan *amqp091.Error
	reopen    func() (rabbitChanLike, chan *amqp091.Error, error)
}

// Event producers can be tested without a live RabbitMQ broker.
var publishEventToRabbit = sendToGlobalRabbit

// setRabbitConnection publishes the RabbitMQ state under rabbitMu. Publishers
// read this state while the reconnection goroutine replaces it, so the swap must
// be atomic with respect to them: without the lock a publisher can observe
// rabbitEnabled==true together with the channel of an already dead connection.
func setRabbitConnection(conn *amqp091.Connection, channel *amqp091.Channel, enabled bool) {
	rabbitMu.Lock()
	defer rabbitMu.Unlock()
	rabbitConn = conn
	rabbitChannel = channel
	rabbitEnabled = enabled
}

// CloseRabbitMQ stops background reconnection and closes any open RabbitMQ
// channel and connection cleanly. Safe to call when RabbitMQ is disabled.
func CloseRabbitMQ() {
	rabbitMu.Lock()
	stopCh := rabbitStopCh
	rabbitStopCh = nil
	conn := rabbitConn
	ch := rabbitChannel
	rabbitConn = nil
	rabbitChannel = nil
	rabbitEnabled = false
	rabbitMu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if ch != nil {
		_ = ch.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// rabbitIsEnabled reports whether publishing is currently possible.
func rabbitIsEnabled() bool {
	rabbitMu.Lock()
	defer rabbitMu.Unlock()
	return rabbitEnabled
}

func openRabbitSession(rabbitURL string) (*amqp091.Connection, *amqp091.Channel, *rabbitSession, error) {
	conn, err := amqp091.Dial(rabbitURL)
	if err != nil {
		return nil, nil, nil, err
	}
	// Register NotifyClose synchronously with a buffered channel before any
	// goroutine starts so rapid drops cannot be missed or block the client.
	connClose := conn.NotifyClose(make(chan *amqp091.Error, 1))

	channel, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	chanClose := channel.NotifyClose(make(chan *amqp091.Error, 1))

	session := &rabbitSession{
		conn:      conn,
		channel:   channel,
		connClose: connClose,
		chanClose: chanClose,
		reopen: func() (rabbitChanLike, chan *amqp091.Error, error) {
			newCh, chErr := conn.Channel()
			if chErr != nil {
				return nil, nil, chErr
			}
			newChClose := newCh.NotifyClose(make(chan *amqp091.Error, 1))
			rabbitMu.Lock()
			if rabbitConn != conn {
				rabbitMu.Unlock()
				_ = newCh.Close()
				return nil, nil, amqp091.ErrClosed
			}
			rabbitChannel = newCh
			rabbitEnabled = true
			rabbitMu.Unlock()
			return newCh, newChClose, nil
		},
	}
	return conn, channel, session, nil
}

// Call this in main() or initialization
func InitRabbitMQ() {
	rabbitURL := os.Getenv("RABBITMQ_URL")
	rabbitQueue = os.Getenv("RABBITMQ_QUEUE")

	if rabbitQueue == "" {
		rabbitQueue = "whatsapp_events" // default queue
	}

	if rabbitURL == "" {
		setRabbitConnection(nil, nil, false)
		log.Info().Msg("RABBITMQ_URL is not set. RabbitMQ publishing disabled.")
		return
	}

	// Attempt to connect with retry
	for attempt := 1; attempt <= maxRetries; attempt++ {
		log.Info().
			Int("attempt", attempt).
			Int("max_retries", maxRetries).
			Msg("Attempting to connect to RabbitMQ")

		conn, channel, session, err := openRabbitSession(rabbitURL)
		if err != nil {
			log.Warn().
				Err(err).
				Int("attempt", attempt).
				Int("max_retries", maxRetries).
				Msg("Failed to connect to RabbitMQ")

			if attempt < maxRetries {
				log.Info().
					Dur("retry_in", retryInterval).
					Msg("Retrying RabbitMQ connection")
				time.Sleep(retryInterval)
				continue
			}

			// Last attempt failed
			setRabbitConnection(nil, nil, false)
			log.Error().
				Err(err).
				Msg("Could not connect to RabbitMQ after all retries. RabbitMQ disabled.")
			return
		}

		// Success!
		rabbitMu.Lock()
		if rabbitStopCh != nil {
			close(rabbitStopCh)
		}
		stopCh := make(chan struct{})
		rabbitStopCh = stopCh
		rabbitConn = conn
		rabbitChannel = channel
		rabbitEnabled = true
		rabbitMu.Unlock()

		log.Info().
			Str("queue", rabbitQueue).
			Int("attempt", attempt).
			Msg("RabbitMQ connection established successfully")

		dial := func() (*rabbitSession, error) {
			url := os.Getenv("RABBITMQ_URL")
			newConn, newCh, newSession, dialErr := openRabbitSession(url)
			if dialErr != nil {
				return nil, dialErr
			}
			rabbitMu.Lock()
			if rabbitStopCh != stopCh {
				rabbitMu.Unlock()
				_ = newCh.Close()
				_ = newConn.Close()
				return nil, amqp091.ErrClosed
			}
			rabbitConn = newConn
			rabbitChannel = newCh
			rabbitEnabled = true
			rabbitMu.Unlock()
			return newSession, nil
		}
		onDown := func() {
			setRabbitConnection(nil, nil, false)
		}
		go runRabbitWatcher(stopCh, session, dial, onDown, retryInterval, rabbitMaxRetryInterval)
		return
	}
}

func runRabbitWatcher(
	stopCh <-chan struct{},
	session *rabbitSession,
	dial func() (*rabbitSession, error),
	onDown func(),
	baseDelay, maxDelay time.Duration,
) {
	if baseDelay <= 0 {
		baseDelay = retryInterval
	}
	if maxDelay < baseDelay {
		maxDelay = baseDelay
	}

	for {
		if session == nil {
			return
		}

		needFullReconnect := false
		if session.conn.IsClosed() {
			log.Warn().Msg("RabbitMQ connection already closed; reconnecting")
			needFullReconnect = true
		} else if session.channel.IsClosed() {
			log.Warn().Msg("RabbitMQ channel closed; attempting channel reopen")
			if session.reopen != nil {
				if newCh, newChClose, err := session.reopen(); err == nil {
					session.channel = newCh
					session.chanClose = newChClose
					log.Info().Msg("RabbitMQ channel reopened successfully")
					continue
				} else {
					log.Warn().Err(err).Msg("Failed to reopen RabbitMQ channel; falling back to full reconnect")
				}
			}
			needFullReconnect = true
		} else {
			select {
			case <-stopCh:
				return
			case err, ok := <-session.connClose:
				if !ok || err == nil {
					log.Warn().Msg("RabbitMQ connection closed cleanly; reconnecting")
				} else {
					log.Error().Err(err).Msg("RabbitMQ connection closed unexpectedly; reconnecting")
				}
				needFullReconnect = true
			case err, ok := <-session.chanClose:
				if !ok || err == nil {
					log.Warn().Msg("RabbitMQ channel closed cleanly; attempting channel reopen")
				} else {
					log.Error().Err(err).Msg("RabbitMQ channel closed unexpectedly; attempting channel reopen")
				}
				if !session.conn.IsClosed() && session.reopen != nil {
					if newCh, newChClose, reopenErr := session.reopen(); reopenErr == nil {
						session.channel = newCh
						session.chanClose = newChClose
						log.Info().Msg("RabbitMQ channel reopened successfully")
						continue
					} else {
						log.Warn().Err(reopenErr).Msg("Failed to reopen RabbitMQ channel; falling back to full reconnect")
					}
				}
				needFullReconnect = true
			}
		}

		if !needFullReconnect {
			continue
		}

		if onDown != nil {
			onDown()
		}
		if session.channel != nil {
			_ = session.channel.Close()
		}
		if session.conn != nil {
			_ = session.conn.Close()
		}

		delay := baseDelay
		for attempt := 1; ; attempt++ {
			timer := time.NewTimer(delay)
			select {
			case <-stopCh:
				timer.Stop()
				return
			case <-timer.C:
			}

			log.Info().Int("attempt", attempt).Dur("backoff", delay).Msg("Reconnecting to RabbitMQ")
			newSession, err := dial()
			if err != nil {
				log.Warn().Err(err).Int("attempt", attempt).Msg("RabbitMQ reconnection failed")
				delay *= 2
				if delay > maxDelay {
					delay = maxDelay
				}
				continue
			}

			log.Info().Int("attempt", attempt).Msg("RabbitMQ reconnected successfully")
			session = newSession
			break
		}
	}
}

// Optionally, allow overriding the queue per message
func PublishToRabbit(data []byte, queueOverride ...string) error {
	// Both calls below write frames on the same shared AMQP channel and must not
	// interleave with another goroutine's, so the lock covers declare + publish
	// as one unit. See rabbitMu.
	rabbitMu.Lock()
	defer rabbitMu.Unlock()

	return publishToRabbitLocked(data, queueOverride...)
}

func publishToRabbitLocked(data []byte, queueOverride ...string) error {
	if !rabbitEnabled || rabbitChannel == nil {
		return nil
	}
	channel := rabbitChannel
	queueName := rabbitQueue
	if len(queueOverride) > 0 && queueOverride[0] != "" {
		queueName = queueOverride[0]
	}
	// Declare queue (idempotent)
	_, err := channel.QueueDeclare(
		queueName,
		true,  // durable
		false, // auto-delete
		false, // exclusive
		false, // no-wait
		nil,   // arguments
	)
	if err != nil {
		log.Error().Err(err).Str("queue", queueName).Msg("Could not declare RabbitMQ queue")
		return err
	}
	err = channel.Publish(
		"",        // exchange (default)
		queueName, // routing key = queue
		false,     // mandatory
		false,     // immediate
		amqp091.Publishing{
			ContentType:  "application/json",
			Body:         data,
			DeliveryMode: amqp091.Persistent,
		},
	)
	if err != nil {
		log.Error().Err(err).Str("queue", queueName).Msg("Could not publish to RabbitMQ")
	} else {
		log.Debug().Str("queue", queueName).Msg("Published message to RabbitMQ")
	}
	return err
}

func sendToGlobalRabbit(jsonData []byte, token string, userID string, queueName ...string) {
	if !rabbitIsEnabled() {
		// Check if RabbitMQ is configured but disabled due to connection issues
		rabbitURL := os.Getenv("RABBITMQ_URL")
		rabbitQueueEnv := os.Getenv("RABBITMQ_QUEUE")

		if rabbitURL != "" || rabbitQueueEnv != "" {
			urlSet := "no"
			if rabbitURL != "" {
				urlSet = "yes"
			}
			queueSet := "no"
			if rabbitQueueEnv != "" {
				queueSet = "yes"
			}
			log.Error().
				Str("rabbitmq_url_set", urlSet).
				Str("rabbitmq_queue_set", queueSet).
				Msg("RabbitMQ is configured but disabled due to connection failure. Event not published to queue.")
		} else {
			log.Debug().Msg("RabbitMQ not configured. Event not published to queue.")
		}
		return
	}

	// Extract instance information
	instance_name := ""
	userinfo, found := userinfocache.Get(token)
	if found {
		instance_name = userinfo.(Values).Get("Name")
	}

	// Parse the original JSON into a map
	var originalData map[string]interface{}
	err := json.Unmarshal(jsonData, &originalData)
	if err != nil {
		log.Error().Err(err).Msg("Failed to unmarshal original JSON data for RabbitMQ")
		return
	}

	// Add the new fields directly to the original data
	originalData["userID"] = userID
	originalData["instanceName"] = instance_name

	// Marshal back to JSON
	enhancedJSON, err := json.Marshal(originalData)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal enhanced data for RabbitMQ")
		return
	}

	err = PublishToRabbit(enhancedJSON, queueName...)
	if err != nil {
		log.Error().Err(err).Msg("Failed to publish to RabbitMQ")
	}
}

func PublishFileErrorToQueue(payload WebhookFileErrorPayload) {

	queueName := *webhookErrorQueueName

	body, err := json.Marshal(payload)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal file error payload for RabbitMQ")
		return
	}

	err = PublishToRabbit(body, queueName)
	if err != nil {
		log.Error().Str("queue", queueName).Msg("Failed to publish file error payload to queue")
	} else {
		log.Info().Str("queue", queueName).Msg("File error payload successfully published to queue")
	}
}

func PublishDataErrorToQueue(payload WebhookErrorPayload) {
	queueName := *webhookErrorQueueName
	body, err := json.Marshal(payload)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal data error payload for RabbitMQ")
		return
	}
	err = PublishToRabbit(body, queueName)
	if err != nil {
		log.Error().Str("queue", queueName).Msg("Failed to publish data error payload to queue")
	} else {
		log.Info().Str("queue", queueName).Msg("Data error payload successfully published to queue")
	}
}

// Allocation occurs only while holding the shared channel lock. Waiting
// publishers retain disk files, not an additional payload-sized byte slice.
func publishMediaToRabbit(body *mediaFile, queue ...string) error {
	rabbitMu.Lock()
	defer rabbitMu.Unlock()
	if !rabbitEnabled {
		return nil
	}
	data, err := os.ReadFile(body.Path)
	if err != nil {
		return err
	}
	return publishToRabbitLocked(data, queue...)
}
