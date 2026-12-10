package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func TestParseStartupConnectSettings(t *testing.T) {
	cases := []struct {
		name    string
		gap     string
		first   string
		want    startupConnectSettings
		wantErr bool
	}{
		{name: "unset", want: startupConnectSettings{}},
		{name: "empty and blank", gap: "  ", first: " ,, ", want: startupConnectSettings{}},
		{name: "zero is off", gap: "0", want: startupConnectSettings{}},
		{name: "zero with unit is off", gap: "0s", want: startupConnectSettings{}},
		{name: "minutes", gap: "10m", want: startupConnectSettings{Gap: 10 * time.Minute}},
		{name: "seconds with spaces", gap: " 30s ", want: startupConnectSettings{Gap: 30 * time.Second}},
		{name: "bad duration uses the default gap, not off", gap: "10min", first: "a", want: startupConnectSettings{Gap: 10 * time.Minute, First: []string{"a"}}, wantErr: true},
		{name: "number without unit", gap: "10", want: startupConnectSettings{Gap: 10 * time.Minute}, wantErr: true},
		{name: "negative", gap: "-5m", want: startupConnectSettings{Gap: 10 * time.Minute}, wantErr: true},
		{name: "the cap itself is valid", gap: "24h", want: startupConnectSettings{Gap: 24 * time.Hour}},
		{name: "above the cap", gap: "24h1s", want: startupConnectSettings{Gap: 10 * time.Minute}, wantErr: true},
		{name: "a huge value", gap: "2562047h", want: startupConnectSettings{Gap: 10 * time.Minute}, wantErr: true},
		{name: "overflow of the duration type", gap: "99999999999h", want: startupConnectSettings{Gap: 10 * time.Minute}, wantErr: true},
		{name: "list is trimmed and deduplicated", gap: "1m", first: " b , a,b,,a ,c", want: startupConnectSettings{Gap: time.Minute, First: []string{"b", "a", "c"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseStartupConnectSettings(tc.gap, tc.first, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			if got.Gap != tc.want.Gap || !reflect.DeepEqual(got.First, tc.want.First) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func startupUsers(names ...string) []startupName {
	users := make([]startupName, len(names))
	for i, name := range names {
		users[i] = startupName{ID: "id-" + name, Name: name}
	}
	return users
}

func startupNames(users []startupName) []string {
	names := make([]string, len(users))
	for i, user := range users {
		names[i] = user.Name
	}
	return names
}

func TestOrderStartupUsers(t *testing.T) {
	cases := []struct {
		name          string
		users         []startupName
		first         []string
		want          []string
		wantUnmatched []string
	}{
		{name: "no users", users: nil, first: []string{"a"}, want: []string{}, wantUnmatched: []string{"a"}},
		{name: "one user", users: startupUsers("a"), want: []string{"a"}},
		{name: "no list sorts by name", users: startupUsers("c", "a", "b"), want: []string{"a", "b", "c"}},
		{name: "list first, in list order, rest by name", users: startupUsers("d", "a", "c", "b"), first: []string{"c", "a"}, want: []string{"c", "a", "b", "d"}},
		{name: "unknown names are reported once and ignored", users: startupUsers("b", "a"), first: []string{"x", "b", "x", "y"}, want: []string{"b", "a"}, wantUnmatched: []string{"x", "y"}},
		{name: "duplicate in the list places a user once", users: startupUsers("b", "a", "c"), first: []string{"c", "c", "b"}, want: []string{"c", "b", "a"}},
		{name: "list names every user", users: startupUsers("a", "b"), first: []string{"b", "a"}, want: []string{"b", "a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, unmatched := orderStartupUsers(tc.users, tc.first)
			if !reflect.DeepEqual(startupNames(got), tc.want) {
				t.Fatalf("order = %v, want %v", startupNames(got), tc.want)
			}
			if !reflect.DeepEqual(unmatched, tc.wantUnmatched) {
				t.Fatalf("unmatched = %v, want %v", unmatched, tc.wantUnmatched)
			}
		})
	}
}

func TestOrderStartupUsersSharedNameKeepsEveryUser(t *testing.T) {
	users := []startupName{{ID: "2", Name: "twin"}, {ID: "1", Name: "twin"}, {ID: "3", Name: "other"}}
	got, unmatched := orderStartupUsers(users, []string{"twin"})
	want := []startupName{{ID: "1", Name: "twin"}, {ID: "2", Name: "twin"}, {ID: "3", Name: "other"}}
	if !reflect.DeepEqual(got, want) || len(unmatched) != 0 {
		t.Fatalf("got %v (unmatched %v), want %v", got, unmatched, want)
	}
	if users[0].ID != "2" {
		t.Fatal("orderStartupUsers changed its input")
	}
}

func TestStartupNextAt(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	gap := 10 * time.Minute
	if got := startupNextAt(time.Time{}, false, gap, now); !got.Equal(now) {
		t.Fatalf("no attempt yet: got %v, want now", got)
	}
	if got := startupNextAt(now.Add(-3*time.Minute), true, gap, now); !got.Equal(now.Add(7 * time.Minute)) {
		t.Fatalf("3 minutes after a start: got %v", got)
	}
	if got := startupNextAt(now.Add(-30*time.Minute), true, gap, now); !got.Equal(now) {
		t.Fatalf("gap already passed: got %v, want now", got)
	}
}

// fakeStartupClock advances only when stagedConnect waits.
type fakeStartupClock struct {
	now   time.Time
	waits []time.Duration
}

func (c *fakeStartupClock) Now() time.Time { return c.now }

func (c *fakeStartupClock) Wait(ctx context.Context, d time.Duration) bool {
	c.waits = append(c.waits, d)
	if d > 0 {
		c.now = c.now.Add(d)
	}
	return ctx.Err() == nil
}

func TestStagedConnectSpacesStartedAttemptsByTheGap(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	begin := clock.now
	var starts []time.Time
	var order []string
	stagedConnect(context.Background(), startupUsers("a", "b", "c"), 10*time.Minute, &startupPendingSet{}, clock.Now, clock.Wait,
		func(user startupName) startupOutcome {
			order = append(order, user.Name)
			starts = append(starts, clock.now)
			return startupStarted
		})
	if !reflect.DeepEqual(order, []string{"a", "b", "c"}) {
		t.Fatalf("order = %v", order)
	}
	want := []time.Time{begin, begin.Add(10 * time.Minute), begin.Add(20 * time.Minute)}
	if !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
	if clock.waits[0] != 0 {
		t.Fatalf("the first session must not wait, waited %v", clock.waits[0])
	}
}

func TestStagedConnectSkippedUserCostsNoGap(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	begin := clock.now
	outcomes := map[string]startupOutcome{"a": startupStarted, "b": startupAlreadyActive, "c": startupNotConnected, "d": startupStarted}
	starts := map[string]time.Time{}
	stagedConnect(context.Background(), startupUsers("a", "b", "c", "d"), 10*time.Minute, &startupPendingSet{}, clock.Now, clock.Wait,
		func(user startupName) startupOutcome {
			starts[user.Name] = clock.now
			return outcomes[user.Name]
		})
	if got := starts["d"].Sub(begin); got != 10*time.Minute {
		t.Fatalf("d started %v after a, want one gap: skips must not add gaps", got)
	}
}

func TestStagedConnectFailedAttemptDoesNotDelayTheNext(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	begin := clock.now
	var secondStart time.Time
	stagedConnect(context.Background(), startupUsers("a", "b"), 5*time.Minute, &startupPendingSet{}, clock.Now, clock.Wait,
		func(user startupName) startupOutcome {
			if user.Name == "b" {
				secondStart = clock.now
				return startupStarted
			}
			return startupFailed
		})
	// "a" never started a session, so "b" is not held back by a gap at all.
	if !secondStart.Equal(begin) {
		t.Fatalf("b started at +%v, want +0", secondStart.Sub(begin))
	}
}

func TestStagedConnectStopsWhenTheContextEnds(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	var attempted []string
	stagedConnect(ctx, startupUsers("a", "b", "c"), time.Minute, &startupPendingSet{}, clock.Now, clock.Wait,
		func(user startupName) startupOutcome {
			attempted = append(attempted, user.Name)
			cancel() // the process starts to stop while "a" is being started
			return startupStarted
		})
	if !reflect.DeepEqual(attempted, []string{"a"}) {
		t.Fatalf("attempted %v, want only a", attempted)
	}
}

func TestStagedConnectWithACancelledContextStartsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	clock := &fakeStartupClock{now: time.Now()}
	stagedConnect(ctx, startupUsers("a"), time.Minute, &startupPendingSet{}, clock.Now, clock.Wait,
		func(startupName) startupOutcome {
			t.Fatal("a session started after the stop")
			return startupStarted
		})
}

func TestStagedConnectNoUsers(t *testing.T) {
	clock := &fakeStartupClock{now: time.Now()}
	stagedConnect(context.Background(), nil, time.Minute, &startupPendingSet{}, clock.Now, clock.Wait,
		func(startupName) startupOutcome {
			t.Fatal("no user to start")
			return startupStarted
		})
	if len(clock.waits) != 0 {
		t.Fatalf("waited %v with no users", clock.waits)
	}
}

func TestSleepContext(t *testing.T) {
	if !sleepContext(context.Background(), 0) || !sleepContext(context.Background(), -time.Second) {
		t.Fatal("a zero or negative wait must return true")
	}
	if !sleepContext(context.Background(), 10*time.Millisecond) {
		t.Fatal("a short wait must return true")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if sleepContext(ctx, time.Hour) {
		t.Fatal("a cancelled wait must return false")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the wait did not end when the context ended")
	}
}

func insertStartupUser(t *testing.T, s *server, id, name string, connected int) {
	t.Helper()
	if _, err := s.db.Exec(
		"INSERT INTO users (id, name, token, connected) VALUES ($1, $2, $3, $4)",
		id, name, "token-"+id, connected,
	); err != nil {
		t.Fatalf("insert user %s: %v", id, err)
	}
}

func TestStartupAttemptSkipsAUserThatNowHasASession(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "waiting", "waiting", 1)
	// /session/connect (or an operator) took the user during the wait: its kill channel is registered.
	kill, _, err := s.prepareClientStart("waiting", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteKillChannel("waiting", kill) })

	if got := s.startupAttempt(startupName{ID: "waiting", Name: "waiting"}); got != startupAlreadyActive {
		t.Fatalf("outcome = %q, want %q", got, startupAlreadyActive)
	}
	// No second session goroutine and no second reservation: the same channel stays registered.
	if current, ok := getKillChannel("waiting"); !ok || current != kill {
		t.Fatal("the kill channel of the active session was replaced")
	}
	if clientManager.GetWhatsmeowClient("waiting") != nil {
		t.Fatal("a client was created for a user that already had a session")
	}
}

func TestStartupAttemptSkipsAUserThatIsNoLongerConnected(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "gone", "gone", 1)
	insertStartupUser(t, s, "off", "off", 1)
	if _, err := s.db.Exec("UPDATE users SET connected=0 WHERE id=$1", "off"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM users WHERE id=$1", "gone"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"gone", "off"} {
		if got := s.startupAttempt(startupName{ID: id, Name: id}); got != startupNotConnected {
			t.Fatalf("%s: outcome = %q, want %q", id, got, startupNotConnected)
		}
		if _, ok := getKillChannel(id); ok {
			t.Fatalf("%s: a session was reserved", id)
		}
	}
}

func TestLoadStartupUserReadsTheConnectedRow(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "u1", "first", 1)
	insertStartupUser(t, s, "u2", "second", 0)
	u, err := s.loadStartupUser("u1")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != "u1" || u.Name != "first" || u.Token != "token-u1" {
		t.Fatalf("unexpected row %+v", u)
	}
	if _, err := s.loadStartupUser("u2"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a connected=0 user must not load, got %v", err)
	}
}

func TestStartupPlan(t *testing.T) {
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	got := startupPlan(startupUsers("a", "b", "c"), at, 10*time.Minute)
	want := map[string]time.Time{"id-a": at, "id-b": at.Add(10 * time.Minute), "id-c": at.Add(20 * time.Minute)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if len(startupPlan(nil, at, time.Minute)) != 0 {
		t.Fatal("no users, no plan")
	}
}

func (p *startupPendingSet) snapshot() map[string]time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]time.Time{}
	for id, at := range p.at {
		out[id] = at
	}
	return out
}

func TestStagedConnectReportsWhoWaitsAndWhen(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	begin := clock.now
	gap := 10 * time.Minute
	pending := &startupPendingSet{}
	seen := map[string]map[string]time.Time{}
	outcomes := map[string]startupOutcome{"a": startupStarted, "b": startupAlreadyActive, "c": startupStarted, "d": startupStarted}
	stagedConnect(context.Background(), startupUsers("a", "b", "c", "d"), gap, pending, clock.Now, clock.Wait,
		func(user startupName) startupOutcome {
			seen[user.Name] = pending.snapshot()
			return outcomes[user.Name]
		})
	// While a starts, the other three wait. The user being started is no longer pending.
	if !reflect.DeepEqual(seen["a"], map[string]time.Time{"id-b": begin.Add(gap), "id-c": begin.Add(2 * gap), "id-d": begin.Add(3 * gap)}) {
		t.Fatalf("while a starts: %v", seen["a"])
	}
	// b was skipped, so c started one gap after a and d is estimated one gap after c.
	if !reflect.DeepEqual(seen["c"], map[string]time.Time{"id-d": begin.Add(2 * gap)}) {
		t.Fatalf("while c starts: %v", seen["c"])
	}
	if got := pending.snapshot(); len(got) != 0 {
		t.Fatalf("pending after the loop: %v", got)
	}
}

func TestStagedConnectClearsPendingWhenStopped(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	pending := &startupPendingSet{}
	stagedConnect(ctx, startupUsers("a", "b", "c"), time.Minute, pending, clock.Now, clock.Wait,
		func(startupName) startupOutcome {
			cancel()
			return startupStarted
		})
	if got := pending.snapshot(); len(got) != 0 {
		t.Fatalf("pending after a stop: %v", got)
	}
}

func TestStagedConnectSkipsAUserDisconnectedDuringTheWait(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	pending := &startupPendingSet{}
	var attempted []string
	stagedConnect(context.Background(), startupUsers("a", "b", "c"), time.Minute, pending, clock.Now, clock.Wait,
		func(user startupName) startupOutcome {
			attempted = append(attempted, user.Name)
			if user.Name == "a" {
				if !pending.take("id-b") { // /session/disconnect of the waiting user b
					t.Fatal("b was not pending")
				}
			}
			return startupStarted
		})
	if !reflect.DeepEqual(attempted, []string{"a", "c"}) {
		t.Fatalf("attempted %v, want a and c", attempted)
	}
}

func startupRequest(t *testing.T, s *server, handler http.HandlerFunc, id string) *httptest.ResponseRecorder {
	t.Helper()
	info := Values{map[string]string{"Id": id, "Name": id, "Token": "token-" + id}}
	req := httptest.NewRequest(http.MethodPost, "/session/x", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", info))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestDisconnectOfAWaitingUserClearsConnectedAndCancelsItsTurn(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "wait", "wait", 1)
	startupPending.setAll(map[string]time.Time{"wait": time.Now().Add(time.Hour)})
	t.Cleanup(startupPending.clear)

	if rec := startupRequest(t, s, s.Disconnect(), "wait"); rec.Code != http.StatusOK {
		t.Fatalf("disconnect of a waiting user: %d %s", rec.Code, rec.Body.String())
	}
	var connected int
	if err := s.db.QueryRow("SELECT connected FROM users WHERE id=$1", "wait").Scan(&connected); err != nil || connected != 0 {
		t.Fatalf("connected = %d, err %v; want 0", connected, err)
	}
	if startupPending.take("wait") {
		t.Fatal("the user is still pending after the disconnect")
	}
	// A second disconnect has nothing to stop: the earlier answer stays.
	if rec := startupRequest(t, s, s.Disconnect(), "wait"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("second disconnect: %d, want 500", rec.Code)
	}
}

func TestStatusAndAdminRowReportAWaitingUserOnly(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "wait", "wait", 1)
	insertStartupUser(t, s, "other", "other", 1)
	at := time.Date(2026, 11, 14, 12, 30, 0, 0, time.UTC)
	startupPending.setAll(map[string]time.Time{"wait": at})
	t.Cleanup(startupPending.clear)

	status := func(id string) map[string]interface{} {
		rec := startupRequest(t, s, s.GetStatus(), id)
		var envelope struct {
			Data map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Data == nil {
			t.Fatalf("status of %s: %v %s", id, err, rec.Body.String())
		}
		return envelope.Data
	}
	waiting := status("wait")
	if waiting["startupPending"] != true || waiting["startupConnectAt"] != "2026-11-14T12:30:00Z" {
		t.Fatalf("waiting user: %v", waiting)
	}
	if waiting["connected"] != false || waiting["loggedIn"] != false {
		t.Fatalf("the booleans must stay as they were: %v", waiting)
	}
	other := status("other")
	if _, ok := other["startupPending"]; ok {
		t.Fatalf("a user that is not waiting must not carry the field: %v", other)
	}
	if _, ok := other["startupConnectAt"]; ok {
		t.Fatalf("a user that is not waiting must not carry the field: %v", other)
	}

	code, resp := adminRequest(t, s, http.MethodGet, "/admin/users", nil)
	if code != http.StatusOK {
		t.Fatalf("admin list: %d", code)
	}
	rows, _ := resp["data"].([]interface{})
	found := 0
	for _, row := range rows {
		user := row.(map[string]interface{})
		_, has := user["startupPending"]
		if user["id"] == "wait" && has && user["startupConnectAt"] == "2026-11-14T12:30:00Z" {
			found++
		}
		if user["id"] == "other" && !has {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("admin rows: %v", rows)
	}
}

func TestAWaitingUserThatTheRouteStartedIsNotReportedAsWaiting(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "taken", "taken", 1)
	startupPending.setAll(map[string]time.Time{"taken": time.Now().Add(time.Hour)})
	t.Cleanup(startupPending.clear)
	kill, _, err := s.prepareClientStart("taken", true) // what /session/connect does
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteKillChannel("taken", kill) })
	if _, ok := startupConnectAt("taken"); ok {
		t.Fatal("a user with a session is not waiting")
	}
}

func TestStagedConnectStartsNothingWhenTheStopComesAfterTheWait(t *testing.T) {
	clock := &fakeStartupClock{now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	pending := &startupPendingSet{}
	// The wait returns true, then the stop arrives before the attempt: the SIGTERM race window.
	wait := func(context.Context, time.Duration) bool {
		cancel()
		return true
	}
	stagedConnect(ctx, startupUsers("a", "b"), time.Minute, pending, clock.Now, wait,
		func(startupName) startupOutcome {
			t.Fatal("a session started after the stop")
			return startupStarted
		})
	if got := pending.snapshot(); len(got) != 0 {
		t.Fatalf("pending after the stop: %v", got)
	}
}

func TestStartupConnectSettingsFromEnv(t *testing.T) {
	cases := []struct {
		name  string
		set   bool
		value string
		want  time.Duration
	}{
		{name: "unset keeps the default path", want: 0},
		{name: "empty", set: true, value: "", want: 0},
		{name: "zero", set: true, value: "0", want: 0},
		{name: "ten minutes", set: true, value: "10m", want: 10 * time.Minute},
		{name: "a typo does not switch the protection off", set: true, value: "10min", want: startupConnectDefaultGap},
		{name: "above the cap", set: true, value: "48h", want: startupConnectDefaultGap},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(startupConnectGapEnv, "")
			if tc.set {
				t.Setenv(startupConnectGapEnv, tc.value)
			}
			t.Setenv(startupConnectFirstEnv, "b,a")
			got := startupConnectSettingsFromEnv()
			if got.Gap != tc.want || !reflect.DeepEqual(got.First, []string{"b", "a"}) {
				t.Fatalf("got %+v, want gap %v", got, tc.want)
			}
		})
	}
}

// lockedBuffer collects zerolog output written from the loop goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	out := &lockedBuffer{}
	previous := log.Logger
	log.Logger = zerolog.New(out)
	t.Cleanup(func() { log.Logger = previous })
	return out
}

func waitForLog(t *testing.T, out *lockedBuffer, text string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), text) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("log never held %q: %s", text, out.String())
}

// stoppedStartupContext makes the loop end at its first check, so no test starts a session.
func stoppedStartupContext(t *testing.T) {
	t.Helper()
	previous := startupConnectCtx
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	startupConnectCtx = ctx
	t.Cleanup(func() { startupConnectCtx = previous })
}

func TestStagedStartupConnectReadsTheConnectedUsersAndStartsTheLoop(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "u1", "zeta", 1)
	insertStartupUser(t, s, "u2", "alpha", 1)
	insertStartupUser(t, s, "u3", "off", 0)
	users, err := s.connectedStartupUsers()
	if err != nil || len(users) != 2 {
		t.Fatalf("connected users = %v, %v", users, err)
	}
	stoppedStartupContext(t)
	out := captureLog(t)
	s.stagedStartupConnect(startupConnectSettings{Gap: time.Hour, First: []string{"alpha", "ghost"}})
	waitForLog(t, out, "Staged startup connect stopped")
	logged := out.String()
	for _, want := range []string{`"order":["alpha","zeta"]`, `"name":"ghost"`, `"remaining":2`} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log lacks %s: %s", want, logged)
		}
	}
	for _, id := range []string{"u1", "u2", "u3"} {
		if _, ok := getKillChannel(id); ok {
			t.Fatalf("%s: a session was reserved", id)
		}
	}
}

func TestConnectOnStartupPicksTheStagedPathFromTheEnvironment(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "u1", "one", 1)
	insertStartupUser(t, s, "u2", "two", 1)
	stoppedStartupContext(t)
	t.Setenv(startupConnectFirstEnv, "")

	t.Setenv(startupConnectGapEnv, "30m")
	out := captureLog(t)
	s.connectOnStartup()
	waitForLog(t, out, "Staged startup connect stopped")
	if strings.Contains(out.String(), "Connect to Whatsapp on startup") {
		t.Fatalf("the staged path must not connect at once: %s", out.String())
	}
}

func TestConnectOnStartupKeepsTheDefaultPathWhenTheGapIsOff(t *testing.T) {
	s := makeTestServer(t)
	// No connected=1 user: the default loop has nothing to start, so no session can dial out.
	insertStartupUser(t, s, "u1", "one", 0)
	t.Setenv(startupConnectGapEnv, "0")
	out := captureLog(t)
	s.connectOnStartup()
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(out.String(), "Staged startup connect") {
		t.Fatalf("gap 0 must keep the default path: %s", out.String())
	}
}

func TestStartupAttemptDoesNotTouchTheCacheOfAUserThatHasASession(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "live", "live", 1)
	kill, _, err := s.prepareClientStart("live", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteKillChannel("live", kill) })
	sentinel := Values{map[string]string{"Id": "live", "Webhook": "sentinel"}}
	userinfocache.Set("token-live", sentinel, cache.NoExpiration)
	t.Cleanup(func() { userinfocache.Delete("token-live") })

	if got := s.startupAttempt(startupName{ID: "live", Name: "live"}); got != startupAlreadyActive {
		t.Fatalf("outcome = %q", got)
	}
	cached, ok := userinfocache.Get("token-live")
	if !ok || cached.(Values).Get("Webhook") != "sentinel" {
		t.Fatalf("the loop overwrote the live cache entry: %v", cached)
	}
}

func TestDisconnectOfAWaitingUserAnswers500WhenTheDatabaseWriteFails(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "wait", "wait", 1)
	startupPending.setAll(map[string]time.Time{"wait": time.Now().Add(time.Hour)})
	t.Cleanup(startupPending.clear)
	if _, err := s.db.Exec("ALTER TABLE users RENAME TO users_gone"); err != nil {
		t.Fatal(err)
	}
	rec := startupRequest(t, s, s.Disconnect(), "wait")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "could not update users table") {
		t.Fatalf("got %d %s, want 500 could not update users table", rec.Code, rec.Body.String())
	}
	if _, ok := startupConnectAt("wait"); !ok {
		t.Fatal("failed cancellation removed the pending turn")
	}
	if _, err := s.db.Exec("ALTER TABLE users_gone RENAME TO users"); err != nil {
		t.Fatal(err)
	}
	if rec := startupRequest(t, s, s.Disconnect(), "wait"); rec.Code != http.StatusOK {
		t.Fatalf("retry disconnect: %d %s", rec.Code, rec.Body.String())
	}
	var connected int
	if err := s.db.QueryRow("SELECT connected FROM users WHERE id=$1", "wait").Scan(&connected); err != nil || connected != 0 {
		t.Fatalf("connected = %d, err %v; want 0", connected, err)
	}
	if _, ok := startupConnectAt("wait"); ok {
		t.Fatal("successful retry left the user pending")
	}
}

func TestParseStartupConnectUntil(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	cases := []struct {
		name      string
		gap       string
		until     string
		wantUntil time.Time
		wantErr   bool
		ended     bool
	}{
		{name: "unset: the gap applies at every start", gap: "10m"},
		{name: "blank is unset", gap: "10m", until: "  "},
		{name: "valid future: staged", gap: "10m", until: future.Format(time.RFC3339), wantUntil: future},
		{name: "valid past: the window is over", gap: "10m", until: now.Add(-time.Hour).Format(time.RFC3339), wantUntil: now.Add(-time.Hour), ended: true},
		{name: "exactly now: a start at the instant is after the window", gap: "10m", until: now.Format(time.RFC3339), wantUntil: now, ended: true},
		{name: "with an offset", gap: "10m", until: "2026-11-14T10:30:00-03:00", wantUntil: time.Date(2026, 11, 14, 13, 30, 0, 0, time.UTC)},
		{name: "bad value: error, the gap applies", gap: "10m", until: "tomorrow", wantErr: true},
		{name: "date without a time zone is bad", gap: "10m", until: "2026-11-14T13:00:00", wantErr: true},
		{name: "gap off: until is ignored, never ended", until: now.Add(-time.Hour).Format(time.RFC3339), wantUntil: now.Add(-time.Hour)},
		{name: "gap 0: until is ignored", gap: "0", until: now.Add(-time.Hour).Format(time.RFC3339), wantUntil: now.Add(-time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseStartupConnectSettings(tc.gap, "", tc.until)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			if !got.Until.Equal(tc.wantUntil) {
				t.Fatalf("until = %v, want %v", got.Until, tc.wantUntil)
			}
			if got.windowEnded(now) != tc.ended {
				t.Fatalf("windowEnded = %v, want %v", got.windowEnded(now), tc.ended)
			}
			if tc.wantErr && got.Gap != 10*time.Minute {
				t.Fatalf("a bad until must leave the gap on, got %v", got.Gap)
			}
		})
	}
}

func TestConnectOnStartupTakesTheDefaultPathAfterTheWindow(t *testing.T) {
	s := makeTestServer(t)
	// Not connected=1: the default loop has nothing to start, so no session can dial out.
	insertStartupUser(t, s, "u1", "one", 0)
	stoppedStartupContext(t) // if the staged path ran, it would log "stopped"
	t.Setenv(startupConnectGapEnv, "10m")
	t.Setenv(startupConnectFirstEnv, "")
	t.Setenv(startupConnectUntilEnv, time.Now().Add(-time.Minute).Format(time.RFC3339))
	out := captureLog(t)
	s.connectOnStartup()
	time.Sleep(50 * time.Millisecond)
	logged := out.String()
	if !strings.Contains(logged, "window ended") {
		t.Fatalf("no window-ended line: %s", logged)
	}
	if strings.Contains(logged, "Staged startup connect stopped") || strings.Contains(logged, `"order"`) {
		t.Fatalf("the staged loop ran after the window: %s", logged)
	}
	startupPending.mu.Lock()
	pending := len(startupPending.at)
	startupPending.mu.Unlock()
	if pending != 0 {
		t.Fatalf("a user is pending after the window: %d", pending)
	}
}

func TestConnectOnStartupStaysStagedBeforeTheWindowEnds(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "u1", "one", 1)
	stoppedStartupContext(t)
	t.Setenv(startupConnectGapEnv, "10m")
	t.Setenv(startupConnectFirstEnv, "")
	t.Setenv(startupConnectUntilEnv, time.Now().Add(time.Hour).Format(time.RFC3339))
	out := captureLog(t)
	s.connectOnStartup()
	waitForLog(t, out, "Staged startup connect stopped")
	if strings.Contains(out.String(), "window ended") {
		t.Fatalf("the window has not ended: %s", out.String())
	}
}

func TestConnectOnStartupBadUntilKeepsTheGap(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "u1", "one", 1)
	stoppedStartupContext(t)
	t.Setenv(startupConnectGapEnv, "10m")
	t.Setenv(startupConnectFirstEnv, "")
	t.Setenv(startupConnectUntilEnv, "next tuesday")
	out := captureLog(t)
	s.connectOnStartup()
	waitForLog(t, out, "Staged startup connect stopped")
	logged := out.String()
	if !strings.Contains(logged, startupConnectUntilEnv) || strings.Contains(logged, "window ended") {
		t.Fatalf("want one ERROR naming the setting and the staged path: %s", logged)
	}
}

// A startup reconnect must use the shared loader, including fields added since
// staging was proposed. Reserve deletion to exercise loading without dialing.
func TestStartupConnectPreservesSharedCacheFields(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "cache-startup", "cache startup", 1)
	if _, err := s.db.Exec("UPDATE users SET qrcode=?, hmac_key=? WHERE id=?", "test-qr", []byte("test-encrypted-key"), "cache-startup"); err != nil {
		t.Fatal(err)
	}
	if err := reserveSessionDeletion("cache-startup"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		releaseSessionDeletion("cache-startup")
		deleteCachedUserInfo("token-cache-startup")
	})
	u, err := s.loadStartupUser("cache-startup")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.connectStartupUser(u); err == nil {
		t.Fatal("deleting user must not start")
	}
	cached, ok := userinfocache.Get(u.Token)
	if !ok {
		t.Fatal("startup did not load the shared user cache")
	}
	info := cached.(Values)
	if info.Get("Qrcode") != "test-qr" || info.Get("HasHmac") != "true" {
		t.Fatalf("shared cache fields lost: QR=%q HasHmac=%q", info.Get("Qrcode"), info.Get("HasHmac"))
	}
}

func TestDisconnectWaitsForStartupReservation(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "starting", "starting", 1)
	t.Cleanup(startupPending.clear)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	defer resume()
	finished := make(chan struct{})
	var kill chan bool
	var startErr error
	go func() {
		defer close(finished)
		stagedConnect(context.Background(), []startupName{{ID: "starting"}}, time.Minute,
			startupPending, time.Now, sleepContext, func(startupName) startupOutcome {
				// The pending entry has gone, but no kill channel exists yet.
				close(entered)
				<-release
				kill, _, startErr = s.prepareClientStart("starting", false)
				if startErr != nil {
					return startupFailed
				}
				return startupStarted
			})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("startup never entered its attempt")
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	disconnecting := make(chan struct{})
	go func() {
		close(disconnecting)
		result <- startupRequest(t, s, s.Disconnect(), "starting")
	}()
	<-disconnecting
	var earlyResponse *httptest.ResponseRecorder
	select {
	case rec := <-result:
		earlyResponse = rec
		t.Errorf("disconnect returned before reservation: %d %s", rec.Code, rec.Body.String())
	case <-time.After(50 * time.Millisecond):
	}
	resume()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not finish")
	}
	if startErr != nil {
		t.Fatal(startErr)
	}
	t.Cleanup(func() { deleteKillChannel("starting", kill) })
	if earlyResponse == nil {
		select {
		case rec := <-result:
			if rec.Code != http.StatusOK {
				t.Fatalf("disconnect: %d %s", rec.Code, rec.Body.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("disconnect did not finish")
		}
	}
	select {
	case <-kill:
	default:
		t.Fatal("disconnect did not signal the newly reserved session")
	}
	var connected int
	if err := s.db.QueryRow("SELECT connected FROM users WHERE id=$1", "starting").Scan(&connected); err != nil || connected != 0 {
		t.Fatalf("connected = %d, err %v; want 0", connected, err)
	}
}
