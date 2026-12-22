package main

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"github.com/rs/zerolog/log"
)

var (
	rabbitConn    rabbitConnLike
	rabbitChannel *amqp091.Channel
	rabbitEnabled bool
	rabbitQueue   string

	// Never hold rabbitMu across network I/O. Shutdown must be able to
	// detach the connection even when a publish is waiting for the broker.
	rabbitMu     sync.Mutex
	rabbitStopCh chan struct{}

	// rabbitPublishMu serializes access to the shared channel.
	// An amqp091.Channel must not be used from several
	// goroutines at once: Channel.Publish holds the channel's internal mutex while
	// it writes the method + header + body frames, but Channel.QueueDeclare does
	// not take that mutex at all. Events are published concurrently (one goroutine
	// per client event, plus the send-message handler) and every publish declares
	// the queue first, so a Queue.Declare frame can be written in the middle of
	// another goroutine's content frames. The broker then closes the whole
	// connection with "unexpected_frame: expected content body, got non content
	// body frame instead" and every event still in flight is lost.
	rabbitPublishMu sync.Mutex
)

const (
	rabbitCloseTimeout     = 5 * time.Second
	retryInterval          = 3 * time.Second
	rabbitMaxRetryInterval = 60 * time.Second
)

type rabbitConnLike interface {
	NotifyClose(chan *amqp091.Error) chan *amqp091.Error
	IsClosed() bool
	CloseDeadline(time.Time) error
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

// A stop channel identifies one lifetime. Compare and update under the
// same lock so an old watcher cannot clear or replace its successor.
func installRabbitConnection(owner chan struct{}, conn rabbitConnLike, channel *amqp091.Channel) bool {
	rabbitMu.Lock()
	defer rabbitMu.Unlock()
	if owner == nil || rabbitStopCh != owner {
		return false
	}
	rabbitConn, rabbitChannel, rabbitEnabled = conn, channel, conn != nil && channel != nil
	return true
}

func replaceRabbitOwner(next chan struct{}, queue string) rabbitConnLike {
	rabbitMu.Lock()
	defer rabbitMu.Unlock()
	if rabbitStopCh != nil {
		close(rabbitStopCh)
	}
	old := rabbitConn
	rabbitStopCh, rabbitQueue = next, queue
	rabbitConn, rabbitChannel, rabbitEnabled = nil, nil, false
	return old
}

// Connection.CloseDeadline also closes its channels. A separate Channel.Close
// would wait for a broker reply before the socket deadline was set.
func closeRabbitConnection(ctx context.Context, conn rabbitConnLike) {
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, rabbitCloseTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := conn.CloseDeadline(deadline); err != nil && err != amqp091.ErrClosed {
			log.Warn().Err(err).Msg("RabbitMQ close failed")
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
		log.Warn().Msg("RabbitMQ shutdown deadline reached")
	}
}

func CloseRabbitMQ() {
	shutdownRabbitMQ(context.Background())
}

func shutdownRabbitMQ(ctx context.Context) {
	closeRabbitConnection(ctx, replaceRabbitOwner(nil, ""))
}

// rabbitIsEnabled reports whether publishing is currently possible.
func rabbitIsEnabled() bool {
	rabbitMu.Lock()
	defer rabbitMu.Unlock()
	return rabbitEnabled
}

func openRabbitSession(rabbitURL string, owner chan struct{}) (*amqp091.Connection, *amqp091.Channel, *rabbitSession, error) {
	conn, err := amqp091.Dial(rabbitURL)
	if err != nil {
		return nil, nil, nil, err
	}
	// Register NotifyClose synchronously with a buffered channel before any
	// goroutine starts so rapid drops cannot be missed or block the client.
	connClose := conn.NotifyClose(make(chan *amqp091.Error, 1))

	channel, err := conn.Channel()
	if err != nil {
		_ = conn.CloseDeadline(time.Now().Add(rabbitCloseTimeout))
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
			if rabbitStopCh != owner || rabbitConn != conn {
				rabbitMu.Unlock()
				// The retired connection owns this channel and closes it.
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

func InitRabbitMQ() {
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		CloseRabbitMQ()
		log.Info().Msg("RABBITMQ_URL is not set. RabbitMQ publishing disabled.")
		return
	}
	queue := os.Getenv("RABBITMQ_QUEUE")
	if queue == "" {
		queue = "whatsapp_events"
	}
	owner := make(chan struct{})
	closeRabbitConnection(context.Background(), replaceRabbitOwner(owner, queue))
	dial := func() (*rabbitSession, error) {
		conn, ch, session, err := openRabbitSession(url, owner)
		if err != nil {
			return nil, err
		}
		if !installRabbitConnection(owner, conn, ch) {
			closeRabbitConnection(context.Background(), conn)
			return nil, amqp091.ErrClosed
		}
		log.Info().Str("queue", queue).Msg("RabbitMQ connected")
		return session, nil
	}
	onDown := func() { installRabbitConnection(owner, nil, nil) }
	// Keep the first attempt synchronous so a healthy broker is ready for
	// startup events. An unavailable broker uses the same retry loop as a drop.
	session, err := dial()
	if err != nil {
		log.Warn().Err(err).Msg("RabbitMQ unavailable at startup, retrying in background")
	}
	go runRabbitWatcher(owner, session, dial, onDown, retryInterval, rabbitMaxRetryInterval)
}

func logRabbitClose(resource string, err *amqp091.Error) {
	event := log.Warn().Str("resource", resource)
	if err != nil {
		event.Err(err)
	}
	event.Msg("RabbitMQ resource closed")
}

func reopenRabbitChannel(session *rabbitSession) bool {
	if session.reopen == nil {
		return false
	}
	ch, notify, err := session.reopen()
	if err != nil {
		log.Warn().Err(err).Msg("RabbitMQ channel reopen failed")
		return false
	}
	session.channel, session.chanClose = ch, notify
	return true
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
		select {
		case <-stopCh:
			return
		default:
		}
		if session != nil {
			channelDown := session.channel.IsClosed()
			if !session.conn.IsClosed() && !channelDown {
				select {
				case <-stopCh:
					return
				case err := <-session.connClose:
					logRabbitClose("connection", err)
				case err := <-session.chanClose:
					logRabbitClose("channel", err)
					channelDown = true
				}
			}
			select {
			case <-stopCh:
				return
			default:
			}
			if channelDown && !session.conn.IsClosed() && reopenRabbitChannel(session) {
				continue
			}
			if onDown != nil {
				onDown()
			}
			closeRabbitConnection(context.Background(), session.conn)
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

			select {
			case <-stopCh:
				return
			default:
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
	// as one unit. See rabbitPublishMu.
	rabbitPublishMu.Lock()
	defer rabbitPublishMu.Unlock()

	return publishToRabbitLocked(data, queueOverride...)
}

func publishToRabbitLocked(data []byte, queueOverride ...string) error {
	rabbitMu.Lock()
	channel, queueName, enabled := rabbitChannel, rabbitQueue, rabbitEnabled
	rabbitMu.Unlock()
	if !enabled || channel == nil {
		return nil
	}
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
	rabbitPublishMu.Lock()
	defer rabbitPublishMu.Unlock()
	if !rabbitIsEnabled() {
		return nil
	}
	data, err := os.ReadFile(body.Path)
	if err != nil {
		return err
	}
	return publishToRabbitLocked(data, queue...)
}
