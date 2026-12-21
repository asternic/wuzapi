package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rabbitmq/amqp091-go"
)

// restoreRabbitState snapshots the package-level RabbitMQ state and restores it
// when the test ends, so these tests do not leak into any other test.
func restoreRabbitState(t *testing.T) {
	t.Helper()

	rabbitMu.Lock()
	conn, channel, enabled := rabbitConn, rabbitChannel, rabbitEnabled
	rabbitMu.Unlock()

	t.Cleanup(func() {
		setRabbitConnection(conn, channel, enabled)
	})
}

// TestRabbitStateHelpers covers the accessors that replaced the bare reads and
// writes of rabbitConn/rabbitChannel/rabbitEnabled.
func TestRabbitStateHelpers(t *testing.T) {
	restoreRabbitState(t)

	setRabbitConnection(nil, nil, false)
	if rabbitIsEnabled() {
		t.Error("rabbitIsEnabled() = true after disabling, want false")
	}

	// A disabled publisher is a no-op and must not touch the nil channel.
	if err := PublishToRabbit([]byte(`{"x":1}`)); err != nil {
		t.Errorf("PublishToRabbit while disabled returned %v, want nil", err)
	}

	setRabbitConnection(nil, nil, true)
	if !rabbitIsEnabled() {
		t.Error("rabbitIsEnabled() = false after enabling, want true")
	}
}

// TestRabbitConnectionSwapConcurrent reproduces the production shape: the broker
// drops the connection, handleConnectionErrors swaps rabbitConn/rabbitChannel/
// rabbitEnabled, and meanwhile event goroutines are calling PublishToRabbit.
//
// The point is the -race build. Before the fix the swap and the publishers
// touched those globals with no synchronization at all, and `go test -race`
// reports a data race here. It stays quiet once every access goes through
// rabbitMu.
//
// Note what this does NOT cover: the frame interleaving on the shared
// amqp091.Channel itself. That one happens inside the library, across a socket,
// and the race detector cannot see it — publishing is kept disabled here so the
// nil channel is never dereferenced.
func TestRabbitConnectionSwapConcurrent(t *testing.T) {
	restoreRabbitState(t)

	setRabbitConnection(nil, nil, false)

	const iterations = 500
	var wg sync.WaitGroup

	// Reconnection goroutine: the disable/enable cycle of handleConnectionErrors.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			setRabbitConnection(nil, nil, false)
		}
	}()

	// Publisher goroutines: what safeGo("sendToGlobalRabbit", ...) in wmiau.go and
	// the `go sendToGlobalRabbit(...)` in handlers.go do on every event.
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if err := PublishToRabbit([]byte(`{"type":"Message"}`)); err != nil {
					t.Errorf("PublishToRabbit returned %v, want nil", err)
					return
				}
				_ = rabbitIsEnabled()
			}
		}()
	}

	wg.Wait()
}

type fakeRabbitCloseable struct {
	closed atomic.Bool
}

func (f *fakeRabbitCloseable) NotifyClose(ch chan *amqp091.Error) chan *amqp091.Error { return ch }
func (f *fakeRabbitCloseable) IsClosed() bool                                         { return f.closed.Load() }
func (f *fakeRabbitCloseable) Close() error {
	f.closed.Store(true)
	return nil
}

func TestRabbitWatcherReopensClosedChannelWithoutDroppingConnection(t *testing.T) {
	conn := &fakeRabbitCloseable{}
	ch1 := &fakeRabbitCloseable{}
	connClose := make(chan *amqp091.Error, 1)
	chanClose1 := make(chan *amqp091.Error, 1)
	reopened := make(chan struct{}, 1)
	var dialCalls atomic.Int32

	session := &rabbitSession{
		conn:      conn,
		channel:   ch1,
		connClose: connClose,
		chanClose: chanClose1,
		reopen: func() (rabbitChanLike, chan *amqp091.Error, error) {
			ch2 := &fakeRabbitCloseable{}
			chClose2 := make(chan *amqp091.Error, 1)
			reopened <- struct{}{}
			return ch2, chClose2, nil
		},
	}

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRabbitWatcher(stopCh, session, func() (*rabbitSession, error) {
			dialCalls.Add(1)
			return nil, errors.New("should not dial")
		}, nil, time.Millisecond, 5*time.Millisecond)
	}()

	// Simulate an AMQP channel exception (e.g. 406 PRECONDITION_FAILED) while conn stays live.
	ch1.closed.Store(true)
	chanClose1 <- &amqp091.Error{Code: 406, Reason: "PRECONDITION_FAILED"}
	close(chanClose1)

	select {
	case <-reopened:
	case <-time.After(2 * time.Second):
		close(stopCh)
		t.Fatal("watcher did not reopen closed channel")
	}

	close(stopCh)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not exit after stop")
	}

	if dialCalls.Load() != 0 {
		t.Fatalf("expected 0 full reconnect dials when connection stayed healthy, got %d", dialCalls.Load())
	}
}

func TestRabbitWatcherRecoversFromCleanCloseAndLongOutage(t *testing.T) {
	conn1 := &fakeRabbitCloseable{}
	ch1 := &fakeRabbitCloseable{}
	connClose1 := make(chan *amqp091.Error, 1)
	chanClose1 := make(chan *amqp091.Error, 1)

	var downCalls atomic.Int32
	var dialAttempts atomic.Int32
	recovered := make(chan struct{}, 1)

	session := &rabbitSession{
		conn:      conn1,
		channel:   ch1,
		connClose: connClose1,
		chanClose: chanClose1,
	}

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRabbitWatcher(stopCh, session, func() (*rabbitSession, error) {
			if dialAttempts.Add(1) <= 12 {
				return nil, errors.New("broker still restarting")
			}
			recovered <- struct{}{}
			return &rabbitSession{
				conn:      &fakeRabbitCloseable{},
				channel:   &fakeRabbitCloseable{},
				connClose: make(chan *amqp091.Error, 1),
				chanClose: make(chan *amqp091.Error, 1),
			}, nil
		}, func() {
			downCalls.Add(1)
		}, time.Millisecond, 2*time.Millisecond)
	}()

	// Clean broker shutdown closes connClose without sending an *amqp091.Error.
	close(connClose1)

	select {
	case <-recovered:
	case <-time.After(3 * time.Second):
		close(stopCh)
		t.Fatal("watcher did not recover from clean close after >10 failed retries")
	}

	close(stopCh)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not exit after stop")
	}

	if downCalls.Load() != 1 {
		t.Fatalf("expected onDown to run once, got %d", downCalls.Load())
	}
	if dialAttempts.Load() != 13 {
		t.Fatalf("expected 13 dial attempts (12 failures + 1 success), got %d", dialAttempts.Load())
	}
}

func TestRabbitWatcherHandlesAlreadyClosedConnection(t *testing.T) {
	conn1 := &fakeRabbitCloseable{}
	conn1.closed.Store(true)
	ch1 := &fakeRabbitCloseable{}
	recovered := make(chan struct{}, 1)

	session := &rabbitSession{
		conn:      conn1,
		channel:   ch1,
		connClose: make(chan *amqp091.Error, 1),
		chanClose: make(chan *amqp091.Error, 1),
	}

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRabbitWatcher(stopCh, session, func() (*rabbitSession, error) {
			recovered <- struct{}{}
			return &rabbitSession{
				conn:      &fakeRabbitCloseable{},
				channel:   &fakeRabbitCloseable{},
				connClose: make(chan *amqp091.Error, 1),
				chanClose: make(chan *amqp091.Error, 1),
			}, nil
		}, nil, time.Millisecond, 2*time.Millisecond)
	}()

	select {
	case <-recovered:
	case <-time.After(2 * time.Second):
		close(stopCh)
		t.Fatal("watcher did not reconnect for connection already closed before select")
	}

	close(stopCh)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not exit after stop")
	}
}
