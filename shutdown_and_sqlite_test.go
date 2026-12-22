package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store"
)

func TestInitializeSQLiteConcurrentReadThenWriteTransactions(t *testing.T) {
	db, err := initializeSQLite(DatabaseConfig{Type: "sqlite", Path: t.TempDir()})
	if err != nil {
		t.Fatalf("initializeSQLite: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)

	if _, err := db.Exec(`CREATE TABLE counters (id TEXT PRIMARY KEY, val INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO counters (id, val) VALUES ('c1', 0)`); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	const workers = 4
	const iters = 10
	errCh := make(chan error, workers*iters)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < iters; i++ {
				tx, err := db.Beginx()
				if err != nil {
					errCh <- err
					return
				}
				var cur int
				if err := tx.Get(&cur, `SELECT val FROM counters WHERE id = 'c1'`); err != nil {
					_ = tx.Rollback()
					errCh <- err
					return
				}
				// Hold the read snapshot briefly so another worker starts a tx
				// before this one upgrades to a write (triggers SQLITE_BUSY_SNAPSHOT
				// under DEFERRED transactions).
				time.Sleep(2 * time.Millisecond)
				if _, err := tx.Exec(`UPDATE counters SET val = ? WHERE id = 'c1'`, cur+1); err != nil {
					_ = tx.Rollback()
					errCh <- err
					return
				}
				if err := tx.Commit(); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent read-then-write transaction failed: %v", err)
	}
	var finalVal int
	if err := db.Get(&finalVal, `SELECT val FROM counters WHERE id = 'c1'`); err != nil {
		t.Fatalf("read final counter: %v", err)
	}
	if finalVal != workers*iters {
		t.Fatalf("final counter = %d, want %d", finalVal, workers*iters)
	}
}

func TestSocketRecoveryReconnectRespectsDialTimeout(t *testing.T) {
	prevTimeout := socketRecoveryDialTimeout
	socketRecoveryDialTimeout = 60 * time.Millisecond
	t.Cleanup(func() { socketRecoveryDialTimeout = prevTimeout })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	c := &recoveryTestClient{connect: func(attemptCtx context.Context) error {
		close(started)
		<-attemptCtx.Done()
		return attemptCtx.Err()
	}}
	r := newSocketRecovery(ctx, cancel, c)
	cm := NewClientManager()
	cm.socketRecoveries["user-timeout"] = r
	runRecoveryTest(t, r, 0)

	r.request(socket.ErrSocketClosed, time.Now())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery dial did not start")
	}

	// stopSocketRecovery(..., false) waits for the ongoing dial without canceling r.ctx.
	// With a bounded dial timeout, it must unblock promptly instead of hanging forever.
	done := make(chan struct{})
	go func() {
		cm.stopSocketRecovery("user-timeout", false)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		cancel()
		t.Fatal("stopSocketRecovery hung indefinitely on unbounded ConnectContext")
	}
	if ctx.Err() != nil {
		t.Fatal("session context should not have been canceled by dial timeout")
	}
}

func TestLogoutWhenDisconnectedDoesNotDisableSocketRecovery(t *testing.T) {
	const userID = "logout-disconnected-recovery-user"
	client := whatsmeow.NewClient(&store.Device{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newSocketRecovery(ctx, cancel, client)

	clientManager.SetWhatsmeowClient(userID, client)
	clientManager.registerSocketRecovery(userID, r)
	t.Cleanup(func() {
		clientManager.removeSocketRecovery(userID, r)
		clientManager.DeleteWhatsmeowClient(userID)
	})

	req := httptest.NewRequest(http.MethodPost, "/session/logout", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	rec := httptest.NewRecorder()
	(&server{}).Logout()(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("Logout when disconnected status = %d, want 500", rec.Code)
	}
	if !r.active() {
		t.Fatal("Logout on a disconnected client permanently stopped socket recovery")
	}
}

func TestShutdownActiveSessionsSignalsAndWaits(t *testing.T) {
	const userID = "shutdown-active-session-user"
	kill := make(chan bool, 1)
	setKillChannel(userID, kill)
	t.Cleanup(func() { deleteKillChannel(userID, kill) })

	stopped := make(chan struct{})
	go func() {
		<-kill
		deleteKillChannel(userID, kill)
		close(stopped)
	}()

	shutdownActiveSessions(2 * time.Second)

	select {
	case <-stopped:
	default:
		t.Fatal("shutdownActiveSessions returned before session stopped")
	}
	if _, ok := getKillChannel(userID); ok {
		t.Fatal("expected kill channel to be cleared after shutdownActiveSessions")
	}
}

func TestSocketRecoveryKeepsSuccessfulConnectionContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var retained context.Context
		client := &recoveryTestClient{connect: func(attempt context.Context) error {
			retained = attempt
			return nil
		}}
		newSocketRecovery(ctx, cancel, client).reconnect("successful-recovery")
		time.Sleep(socketRecoveryDialTimeout + time.Second)
		synctest.Wait()
		if retained == nil || retained.Err() != nil {
			t.Fatal("dial timeout canceled a successful connection")
		}
		cancel()
		if retained.Err() != context.Canceled {
			t.Fatal("recovered connection outlived session")
		}
	})
}

func TestShutdownRejectsInFlightStagedReservation(t *testing.T) {
	const id = "late-startup"
	s := makeTestServer(t)
	insertStartupUser(t, s, id, id, 1)
	previous := startupConnectCtx
	ctx, cancel := context.WithCancel(context.Background())
	startupConnectCtx = ctx
	defer func() { cancel(); startupConnectCtx = previous }()
	pending := &startupPendingSet{at: map[string]time.Time{id: time.Now()}}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var startErr error
	go func() {
		defer close(done)
		pending.startAttempt(ctx, startupName{ID: id}, func(startupName) startupOutcome {
			close(entered)
			<-release
			_, _, startErr = s.prepareClientStart(id, false)
			if startErr != nil {
				return startupFailed
			}
			return startupStarted
		})
	}()
	<-entered
	cancel()
	shutdownActiveSessions(time.Second)
	close(release)
	<-done
	if ch, ok := getKillChannel(id); ok {
		deleteKillChannel(id, ch)
		t.Fatal("staged session registered after shutdown snapshot")
	}
	if !errors.Is(startErr, context.Canceled) {
		t.Fatalf("reservation error = %v", startErr)
	}
}

func TestDisconnectCannotStopReplacementDuringDatabaseWrite(t *testing.T) {
	const id = "replacement"
	s := makeTestServer(t)
	insertStartupUser(t, s, id, id, 1)
	s.db.SetMaxOpenConns(1)
	// Hold the only connection until the old session has released its slot.
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	kill := make(chan bool, 1)
	setKillChannel(id, kill)
	defer deleteKillChannel(id, kill)
	old := whatsmeow.NewClient(&store.Device{}, nil)
	clientManager.SetWhatsmeowClient(id, old)
	defer clientManager.DeleteWhatsmeowClient(id)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newSocketRecovery(ctx, cancel, old)
	if !clientManager.registerSocketRecovery(id, r) {
		t.Fatal("registration failed")
	}
	defer clientManager.removeSocketRecovery(id, r)
	req := httptest.NewRequest(http.MethodPost, "/session/disconnect", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": id}}))
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); s.Disconnect()(rec, req) }()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session cancellation waited for database")
	}
	clientManager.removeSocketRecovery(id, r)
	clientManager.DeleteWhatsmeowClient(id)
	deleteKillChannel(id, kill)
	// Simulate a replacement installed outside normal admission. Even then
	// the old request must not look up a new client during its final cleanup.
	next := make(chan bool, 1)
	setKillChannel(id, next)
	defer deleteKillChannel(id, next)
	fresh := whatsmeow.NewClient(&store.Device{}, nil)
	clientManager.SetWhatsmeowClient(id, fresh)
	conn.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect blocked")
	}
	if rec.Code != http.StatusOK || clientManager.GetWhatsmeowClient(id) != fresh || len(next) != 0 {
		t.Fatal("old disconnect affected replacement")
	}
	deleteKillChannel(id, next)
	clientManager.DeleteWhatsmeowClient(id)
	ch, _, err := s.prepareClientStart(id, false)
	if err != nil {
		t.Fatal(err)
	}
	deleteKillChannel(id, ch)
}
