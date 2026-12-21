package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Staged startup connect.
//
// connectOnStartup connects every connected=1 session in the same second. With
// WUZAPI_STARTUP_CONNECT_GAP set, the sessions connect one at a time instead: the first at
// once, each next one the gap after the previous one STARTED. The loop runs in its own goroutine,
// so the HTTP server and /health never wait for it.
//
//	WUZAPI_STARTUP_CONNECT_GAP    Go duration ("10m", "30s", at most 24h). Unset, empty or "0": all at
//	                              once (the off state, the default). A value that is SET but unparsable,
//	                              negative or above 24h ("10min" is a typo, not a request to turn the
//	                              protection off): one ERROR log and the default gap of 10m.
//	WUZAPI_STARTUP_CONNECT_FIRST  Comma list of users.name that connect first, in that order. Every
//	                              other connected=1 user follows, sorted by name. Used only with a gap.
//	WUZAPI_STARTUP_CONNECT_UNTIL  RFC3339 instant, a one-shot window. Unset or empty: the gap applies at
//	                              every start. Set and valid: the gap applies only to a process that
//	                              starts BEFORE the instant; a start at or after it connects every
//	                              session at once (the default) and logs one INFO line. Set but unparsable:
//	                              one ERROR and the gap applies. Decided once, at process start. Ignored
//	                              with no gap. After the window no loop runs, so no user is ever pending.
//
// A user the loop still holds reports startupPending and startupConnectAt (an estimate: a skipped
// user moves the later ones earlier) in /session/status and in the /admin/users row, so a caller can
// tell a waiting session from a stopped one. The flag ends when the loop takes the user for its turn,
// when /session/disconnect drops it, or when the loop ends. A disconnect during the wait keeps the
// user from connecting at its turn.
const (
	startupConnectGapEnv   = "WUZAPI_STARTUP_CONNECT_GAP"
	startupConnectFirstEnv = "WUZAPI_STARTUP_CONNECT_FIRST"
	startupConnectUntilEnv = "WUZAPI_STARTUP_CONNECT_UNTIL"

	// startupConnectDefaultGap replaces a gap that is set but invalid: a typo must not switch the
	// protection off. startupConnectMaxGap also keeps time.Duration(i)*gap far from overflow.
	startupConnectDefaultGap = 10 * time.Minute
	startupConnectMaxGap     = 24 * time.Hour
)

// startupConnectCtx ends when the process starts to stop (the HTTP signal handler calls
// stopStartupConnect). The loop checks it before it waits and again right before it starts a
// session, which narrows the window but cannot close it: a session that prepareClientStart has
// already reserved is not undone, and the process then exits within the shutdown timeout anyway.
var startupConnectCtx, stopStartupConnect = context.WithCancel(context.Background())

type startupConnectSettings struct {
	Gap   time.Duration
	First []string
	Until time.Time // zero: no window
}

// windowEnded reports that a gap is set but the one-shot window is over at now: the process then
// takes the default all-at-once path.
func (s startupConnectSettings) windowEnded(now time.Time) bool {
	return s.Gap > 0 && !s.Until.IsZero() && !now.Before(s.Until)
}

// parseStartupConnectSettings reads the two settings. An unset, empty or zero gap is off. A gap
// that is set but invalid (unparsable, negative, above 24h) comes back as the default gap together
// with the error; the caller logs the error once and goes on.
func parseStartupConnectSettings(gapText, firstText, untilText string) (startupConnectSettings, error) {
	var settings startupConnectSettings
	var gapErr, untilErr error
	if untilText = strings.TrimSpace(untilText); untilText != "" {
		until, err := time.Parse(time.RFC3339, untilText)
		if err != nil {
			untilErr = fmt.Errorf("invalid %s %q (the gap applies): %w", startupConnectUntilEnv, untilText, err)
		} else {
			settings.Until = until
		}
	}
	if gapText = strings.TrimSpace(gapText); gapText != "" {
		gap, err := time.ParseDuration(gapText)
		switch {
		case err != nil:
			gapErr = fmt.Errorf("invalid %s %q: %w", startupConnectGapEnv, gapText, err)
		case gap < 0:
			gapErr = fmt.Errorf("invalid %s %q: negative", startupConnectGapEnv, gapText)
		case gap > startupConnectMaxGap:
			gapErr = fmt.Errorf("invalid %s %q: above %s", startupConnectGapEnv, gapText, startupConnectMaxGap)
		default:
			settings.Gap = gap
		}
		if gapErr != nil {
			settings.Gap = startupConnectDefaultGap
		}
	}
	seen := map[string]bool{}
	for _, name := range strings.Split(firstText, ",") {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		settings.First = append(settings.First, name)
	}
	return settings, errors.Join(gapErr, untilErr)
}

// startupName is what the ordering needs of a connected=1 user. users.name is not unique.
type startupName struct {
	ID   string
	Name string
}

// orderStartupUsers puts the users named in first at the front, in the order of first, and the
// rest after them. Inside each group the order is by name, then by id. A name in first that
// matches no user comes back in unmatched, once.
func orderStartupUsers(users []startupName, first []string) (ordered []startupName, unmatched []string) {
	sorted := append([]startupName(nil), users...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].ID < sorted[j].ID
	})
	placed := map[string]bool{}
	seenName := map[string]bool{}
	for _, name := range first {
		if seenName[name] {
			continue
		}
		seenName[name] = true
		found := false
		for _, user := range sorted {
			if user.Name == name && !placed[user.ID] {
				placed[user.ID] = true
				ordered = append(ordered, user)
				found = true
			}
		}
		if !found {
			unmatched = append(unmatched, name)
		}
	}
	for _, user := range sorted {
		if !placed[user.ID] {
			ordered = append(ordered, user)
		}
	}
	return ordered, unmatched
}

// startupNextAt is when the next attempt may start: the gap after the previous attempt STARTED,
// or now when there was none or that time has passed.
func startupNextAt(lastStart time.Time, started bool, gap time.Duration, now time.Time) time.Time {
	if !started {
		return now
	}
	if next := lastStart.Add(gap); next.After(now) {
		return next
	}
	return now
}

// startupPlan estimates the start time of each user: the first at nextAt, each next one a gap later.
func startupPlan(users []startupName, nextAt time.Time, gap time.Duration) map[string]time.Time {
	plan := make(map[string]time.Time, len(users))
	for i, user := range users {
		plan[user.ID] = nextAt.Add(time.Duration(i) * gap)
	}
	return plan
}

// startupPendingSet holds the users the staged loop has not started yet, with their estimated start.
type startupPendingSet struct {
	// Serialize pending cancellation with the entire attempt, including the
	// reservation of its kill channel. Do not hold mu across database work.
	transition sync.Mutex
	mu         sync.Mutex
	at         map[string]time.Time
}

var startupPending = &startupPendingSet{at: map[string]time.Time{}}

func (p *startupPendingSet) setAll(plan map[string]time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at = plan
}

// retime moves the estimate of the users that are still pending. It never adds a user back.
func (p *startupPendingSet) retime(plan map[string]time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range p.at {
		if at, ok := plan[id]; ok {
			p.at[id] = at
		}
	}
}

// take removes a pending user. Production callers hold transition while
// starting or cancelling; mu also protects status reads and schedule updates.
func (p *startupPendingSet) take(userID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.at[userID]
	delete(p.at, userID)
	return ok
}

// startAttempt closes the gap between removing a pending entry and reserving
// its session. Disconnect waits until the reservation can be observed.
func (p *startupPendingSet) startAttempt(ctx context.Context, user startupName, attempt func(startupName) startupOutcome) startupOutcome {
	p.transition.Lock()
	defer p.transition.Unlock()
	if ctx.Err() != nil || !p.take(user.ID) {
		return startupDisconnected
	}
	return attempt(user)
}

// cancelStartupPending persists cancellation before removing the queued turn.
// A failed write leaves the turn intact, so the request can be retried.
func (s *server) cancelStartupPending(userID string, clearEvents bool) (bool, error) {
	startupPending.transition.Lock()
	defer startupPending.transition.Unlock()
	startupPending.mu.Lock()
	_, waiting := startupPending.at[userID]
	startupPending.mu.Unlock()
	if !waiting {
		return false, nil
	}
	if err := s.setDisconnectedState(userID, clearEvents); err != nil {
		return true, err
	}
	startupPending.take(userID)
	return true, nil
}

func (p *startupPendingSet) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at = map[string]time.Time{}
}

// startupConnectAt is the estimated start of a user that still waits for its turn. A user that
// /session/connect started during the wait is not waiting any more.
func startupConnectAt(userID string) (time.Time, bool) {
	startupPending.mu.Lock()
	at, ok := startupPending.at[userID]
	startupPending.mu.Unlock()
	if !ok || sessionActive(userID) {
		return time.Time{}, false
	}
	return at, true
}

// addStartupPending adds startupPending and startupConnectAt to a status or admin row.
func addStartupPending(fields map[string]interface{}, userID string) {
	if at, ok := startupConnectAt(userID); ok {
		fields["startupPending"] = true
		fields["startupConnectAt"] = at.UTC().Format(time.RFC3339)
	}
}

type startupOutcome string

const (
	startupStarted       startupOutcome = "started"
	startupAlreadyActive startupOutcome = "skipped, already connected or connecting"
	startupNotConnected  startupOutcome = "skipped, no longer connected=1"
	startupDisconnected  startupOutcome = "skipped, disconnected during the wait"
	startupFailed        startupOutcome = "not started"
)

// stagedConnect walks users in order. Only a started attempt sets the next start time: a skipped
// user costs no gap, and a slow or failing session never holds the others, because attempt only
// starts the session goroutine. pending shows which users still wait; the loop takes a user from it
// at its turn and skips a user that /session/disconnect took during the wait.
func stagedConnect(
	ctx context.Context,
	users []startupName,
	gap time.Duration,
	pending *startupPendingSet,
	now func() time.Time,
	wait func(context.Context, time.Duration) bool,
	attempt func(startupName) startupOutcome,
) {
	pending.setAll(startupPlan(users, now(), gap))
	runStagedConnect(ctx, users, gap, pending, now, wait, attempt)
}

func runStagedConnect(
	ctx context.Context,
	users []startupName,
	gap time.Duration,
	pending *startupPendingSet,
	now func() time.Time,
	wait func(context.Context, time.Duration) bool,
	attempt func(startupName) startupOutcome,
) {
	var lastStart time.Time
	started := false
	defer pending.clear()
	for i, user := range users {
		if d := startupNextAt(lastStart, started, gap, now()).Sub(now()); !wait(ctx, d) {
			log.Warn().Int("remaining", len(users)-i).Msg("Staged startup connect stopped")
			return
		}
		outcome := pending.startAttempt(ctx, user, attempt)
		if ctx.Err() != nil {
			log.Warn().Int("remaining", len(users)-i).Msg("Staged startup connect stopped")
			return
		}
		if outcome == startupStarted {
			lastStart = now()
			started = true
		}
		if i+1 < len(users) {
			pending.retime(startupPlan(users[i+1:], startupNextAt(lastStart, started, gap, now()), gap))
		}
		event := log.Info().
			Str("user", user.Name).
			Str("position", fmt.Sprintf("%d/%d", i+1, len(users))).
			Str("outcome", string(outcome))
		if i+1 < len(users) {
			event = event.Time("next_at", startupNextAt(lastStart, started, gap, now()))
		}
		event.Msg("Staged startup connect")
	}
	log.Info().Int("users", len(users)).Msg("Staged startup connect finished")
}

// sleepContext waits d, or returns false as soon as ctx ends.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	return ctx.Err() == nil
}

func startupConnectSettingsFromEnv() startupConnectSettings {
	settings, err := parseStartupConnectSettings(os.Getenv(startupConnectGapEnv), os.Getenv(startupConnectFirstEnv), os.Getenv(startupConnectUntilEnv))
	if err != nil {
		log.Error().Err(err).Str("default_gap", startupConnectDefaultGap.String()).Msg("Invalid staged startup connect setting; a bad gap uses the default, a bad until is ignored")
	}
	return settings
}

// stagedStartupConnect reads the connected=1 users, orders them and starts the loop in the
// background. It returns at once. The loop reads each user again at its turn: a user that was
// disconnected, deleted or connected by /session/connect in the meantime is not connected twice.
func (s *server) stagedStartupConnect(settings startupConnectSettings) {
	users, err := s.connectedStartupUsers()
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
		return
	}
	ordered, unmatched := orderStartupUsers(users, settings.First)
	for _, name := range unmatched {
		log.Warn().Str("name", name).Msg(startupConnectFirstEnv + " names no connected user; ignored")
	}
	names := make([]string, len(ordered))
	for i, user := range ordered {
		names[i] = user.Name
	}
	log.Info().Str("gap", settings.Gap.String()).Strs("order", names).Msg("Staged startup connect")
	// Populate pending synchronously before launching the background goroutine so
	// immediate /session/status or /session/disconnect calls see the queued plan.
	startupPending.setAll(startupPlan(ordered, time.Now(), settings.Gap))
	go runStagedConnect(startupConnectCtx, ordered, settings.Gap, startupPending, time.Now, sleepContext, s.startupAttempt)
}

// connectedStartupUsers lists the connected=1 users. A scan error ends the list, like connectOnStartup.
func (s *server) connectedStartupUsers() ([]startupName, error) {
	rows, err := s.db.Queryx("SELECT id,name FROM users WHERE connected=1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []startupName
	for rows.Next() {
		var user startupName
		if err := rows.Scan(&user.ID, &user.Name); err != nil {
			log.Error().Err(err).Msg("DB Problem")
			break
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

// startupAttempt connects one user at its turn. The active check is prepareClientStart, the
// reservation /session/connect also takes: under proxyPoolMu it refuses a user that has a kill
// channel or a connected client, and otherwise registers the kill channel. A user connected by
// the route during the wait therefore never gets a second client. The check before it keeps the loop
// from overwriting the userinfocache entry of a user that the route already connected.
func (s *server) startupAttempt(user startupName) startupOutcome {
	if sessionActive(user.ID) {
		return startupAlreadyActive
	}
	u, err := s.loadStartupUser(user.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return startupNotConnected
	}
	if err != nil {
		log.Error().Err(err).Str("user", user.Name).Msg("DB Problem")
		return startupFailed
	}
	switch err := s.connectStartupUser(u); {
	case errors.Is(err, errSessionActive):
		return startupAlreadyActive
	case err != nil:
		return startupFailed
	}
	return startupStarted
}

func (s *server) loadStartupUser(userID string) (startupUser, error) {
	return scanStartupUser(s.db.QueryRowx(s.db.Rebind(startupUsersQuery+" AND id=?"), userID))
}

// startupUsersQuery selects the identity of each connected=1 user. Session
// settings are loaded through cachedUserInfo, like the HTTP connect route.
const startupUsersQuery = "SELECT id,name,token FROM users WHERE connected=1"

type startupUser struct {
	ID    string
	Name  string
	Token string
}

func scanStartupUser(row interface{ Scan(dest ...any) error }) (startupUser, error) {
	var u startupUser
	err := row.Scan(&u.ID, &u.Name, &u.Token)
	return u, err
}
