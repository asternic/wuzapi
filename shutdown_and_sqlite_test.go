package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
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
