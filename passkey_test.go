package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/gorilla/mux"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// ===================== Test helpers =====================

// resetPasskeyMap clears the global pending passkey map and registers a
// cleanup so it is always cleared after each test finishes.
func resetPasskeyMap(t *testing.T) {
	t.Helper()
	pendingPasskeyMu.Lock()
	pendingPasskeyRequests = make(map[string]*PendingPasskeyState)
	pendingPasskeyMu.Unlock()
	t.Cleanup(func() {
		pendingPasskeyMu.Lock()
		pendingPasskeyRequests = make(map[string]*PendingPasskeyState)
		pendingPasskeyMu.Unlock()
	})
}

// addTestUserForPasskey inserts a minimal user row and returns its ID.
func addTestUserForPasskey(t *testing.T, s *server, token string) string {
	t.Helper()
	userID := "test-user-" + token
	_, err := s.db.Exec(
		"INSERT INTO users (id, name, token) VALUES (?, ?, ?)",
		userID, "Test User", token,
	)
	if err != nil {
		t.Fatalf("insert test user: %v", err)
	}
	return userID
}

// injectUserInfo simulates the authalice middleware by placing a Values
// context value on the request.
func injectUserInfo(r *http.Request, userID string) *http.Request {
	v := Values{map[string]string{
		"Id":    userID,
		"Token": "test-token",
	}}
	return r.WithContext(context.WithValue(r.Context(), "userinfo", v))
}

// parseResponse unmarshals the recorder body and returns the map.
func parseResponse(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON response: %v\nbody: %s", err, w.Body.String())
	}
	return resp
}

// assertErrorBody checks that the response is a JSON-RPC-style error
// envelope (as returned by s.Respond with an error) and that the error
// message contains the expected substring.
func assertErrorBody(t *testing.T, w *httptest.ResponseRecorder, expectedStatus int, substr string) {
	t.Helper()
	if w.Code != expectedStatus {
		t.Fatalf("expected status %d, got %d", expectedStatus, w.Code)
	}
	resp := parseResponse(t, w)
	if resp["success"] != false {
		t.Fatalf("expected success=false, got %v", resp["success"])
	}
	errMsg, _ := resp["error"].(string)
	if !strings.Contains(errMsg, substr) {
		t.Fatalf("expected error to contain %q, got %q", substr, errMsg)
	}
}

// ===================== Memory / lifecycle tests =====================

func TestPendingPasskeyState_Lifecycle(t *testing.T) {
	resetPasskeyMap(t)

	t.Run("empty_map_returns_nil", func(t *testing.T) {
		if pk := peekPendingPasskey("u1"); pk != nil {
			t.Fatalf("peek expected nil, got %+v", pk)
		}
		if consumePendingPasskey("u1", nil) {
			t.Fatal("consumed missing state")
		}
	})

	t.Run("peek_is_non_destructive", func(t *testing.T) {
		state := &PendingPasskeyState{Request: &events.PairPasskeyRequest{}}
		storePendingPasskey("u2", state)

		if pk := peekPendingPasskey("u2"); pk == nil {
			t.Fatal("first peek: expected state")
		}
		if pk := peekPendingPasskey("u2"); pk == nil {
			t.Fatal("second peek: expected state again")
		}
	})

	t.Run("consume_removes_state", func(t *testing.T) {
		state := &PendingPasskeyState{Request: &events.PairPasskeyRequest{}}
		storePendingPasskey("u3", state)

		if !consumePendingPasskey("u3", state) {
			t.Fatal("consume: expected state")
		}
		if pk := peekPendingPasskey("u3"); pk != nil {
			t.Fatal("after consume: expected nil")
		}
	})

	t.Run("double_consume_returns_nil", func(t *testing.T) {
		state := &PendingPasskeyState{Request: &events.PairPasskeyRequest{}}
		storePendingPasskey("u4", state)

		consumePendingPasskey("u4", state)
		if consumePendingPasskey("u4", state) {
			t.Fatal("second consume should return nil")
		}
	})
}

func TestPendingPasskeyState_DeleteExplicitly(t *testing.T) {
	resetPasskeyMap(t)

	storePendingPasskey("d1", &PendingPasskeyState{Request: &events.PairPasskeyRequest{}})
	if peekPendingPasskey("d1") == nil {
		t.Fatal("expected state after store")
	}

	consumePendingPasskey("d1", peekPendingPasskey("d1"))
	if peekPendingPasskey("d1") != nil {
		t.Fatal("expected nil after explicit delete")
	}
}

func TestPendingPasskeyState_IsolationBetweenUsers(t *testing.T) {
	resetPasskeyMap(t)

	storePendingPasskey("iso-a", &PendingPasskeyState{Request: &events.PairPasskeyRequest{}})
	storePendingPasskey("iso-b", &PendingPasskeyState{Request: &events.PairPasskeyRequest{}})

	consumePendingPasskey("iso-a", peekPendingPasskey("iso-a"))

	if peekPendingPasskey("iso-a") != nil {
		t.Fatal("user-a should be consumed")
	}
	if peekPendingPasskey("iso-b") == nil {
		t.Fatal("user-b should still be present")
	}
}

func TestPendingPasskeyState_Overwrite(t *testing.T) {
	resetPasskeyMap(t)

	state1 := &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{},
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}
	state2 := &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{},
		CreatedAt: time.Now(),
	}

	storePendingPasskey("ow", state1)
	storePendingPasskey("ow", state2) // overwrite

	pk := peekPendingPasskey("ow")
	if pk == nil {
		t.Fatal("expected state after overwrite")
	}
	if pk.CreatedAt.Before(state2.CreatedAt.Add(-time.Second)) {
		t.Fatal("second store should have overwritten the first")
	}
}

func TestPendingPasskeyState_TTLExpiry(t *testing.T) {
	resetPasskeyMap(t)

	// Inject an old state directly (bypass store to set CreatedAt in the past)
	pendingPasskeyMu.Lock()
	pendingPasskeyRequests["old-user"] = &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{},
		CreatedAt: time.Now().Add(-20 * time.Minute),
	}
	pendingPasskeyMu.Unlock()

	// Simulate cleanup (mirrors the goroutine logic)
	now := time.Now()
	pendingPasskeyMu.Lock()
	for uid, st := range pendingPasskeyRequests {
		if now.Sub(st.CreatedAt) > passkeyStateTTL {
			delete(pendingPasskeyRequests, uid)
		}
	}
	pendingPasskeyMu.Unlock()

	if peekPendingPasskey("old-user") != nil {
		t.Fatal("expired state should have been cleaned up")
	}
}

func TestPendingPasskeyState_FreshStateSurvivesCleanup(t *testing.T) {
	resetPasskeyMap(t)

	storePendingPasskey("fresh", &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{},
		CreatedAt: time.Now(),
	})

	now := time.Now()
	pendingPasskeyMu.Lock()
	for uid, st := range pendingPasskeyRequests {
		if now.Sub(st.CreatedAt) > passkeyStateTTL {
			delete(pendingPasskeyRequests, uid)
		}
	}
	pendingPasskeyMu.Unlock()

	if peekPendingPasskey("fresh") == nil {
		t.Fatal("fresh state should survive cleanup")
	}
}

// getData extracts the "data" field from the standard s.Respond envelope.
func getData(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	resp := parseResponse(t, w)
	data, _ := resp["data"].(map[string]interface{})
	if data == nil {
		t.Fatalf("expected data field in response, got: %v", resp)
	}
	return data
}

// ===================== HTTP handler: GetPasskeyStatus =====================

func TestGetPasskeyStatus_NoPending(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "ps-np")

	req := httptest.NewRequest("GET", "/session/passkey-status", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.GetPasskeyStatus()(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	data := getData(t, w)
	if data["passkeyPending"] != false {
		t.Fatalf("expected passkeyPending=false, got %v", data["passkeyPending"])
	}
	if data["publicKey"] != nil {
		t.Fatalf("expected publicKey=nil, got %v", data["publicKey"])
	}
}

func TestGetPasskeyStatus_WithPending(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "ps-wp")

	fakePK := &types.WebAuthnPublicKey{RelyingPartID: "whatsapp.com", Timeout: 600000}
	storePendingPasskey(userID, &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{PublicKey: fakePK},
		CreatedAt: time.Now(),
	})

	req := httptest.NewRequest("GET", "/session/passkey-status", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.GetPasskeyStatus()(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	data := getData(t, w)
	if data["passkeyPending"] != true {
		t.Fatalf("expected passkeyPending=true, got %v", data["passkeyPending"])
	}
	if data["publicKey"] == nil {
		t.Fatal("expected publicKey to be non-nil")
	}
}

func TestGetPasskeyStatus_StateWithNilRequest(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "ps-nr")

	// Store a state where Request is nil
	pendingPasskeyMu.Lock()
	pendingPasskeyRequests[userID] = &PendingPasskeyState{
		Request:   nil,
		CreatedAt: time.Now(),
	}
	pendingPasskeyMu.Unlock()

	req := httptest.NewRequest("GET", "/session/passkey-status", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.GetPasskeyStatus()(w, req)

	data := getData(t, w)
	// Request is nil → passkeyPending should be false
	if data["passkeyPending"] != false {
		t.Fatalf("expected passkeyPending=false when Request=nil, got %v", data["passkeyPending"])
	}
}

// ===================== HTTP handler: GetQR =====================

// TestGetQR_NoSession_ReturnsNoSession verifies that GetQR returns a 500
// with "no session" when the clientManager has no client for this user.
// This is the realistic path since we cannot spin up a real whatsmeow
// client in a unit test.
func TestGetQR_NoSession_ReturnsNoSession(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "qr-ns")

	req := httptest.NewRequest("GET", "/session/qr", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.GetQR()(w, req)

	// GetQR checks clientManager first → no client = "no session" error
	assertErrorBody(t, w, http.StatusInternalServerError, "no session")
}

// TestGetQR_NoSession_DoesNotLeakPasskey verifies that even when a
// passkey is pending, the "no session" check happens first. The passkey
// state should remain unconsumed.
func TestGetQR_NoSession_DoesNotLeakPasskey(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "qr-leak")

	fakePK := &types.WebAuthnPublicKey{RelyingPartID: "whatsapp.com"}
	storePendingPasskey(userID, &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{PublicKey: fakePK},
		CreatedAt: time.Now(),
	})

	req := httptest.NewRequest("GET", "/session/qr", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.GetQR()(w, req)

	// Should fail with "no session"
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", w.Code)
	}

	// Passkey state should NOT have been consumed
	if pk := peekPendingPasskey(userID); pk == nil {
		t.Fatal("passkey state should still exist after GetQR 'no session' error")
	}
}

// ===================== HTTP handler: PasskeyResponse =====================

func TestPasskeyResponse_NoPendingReturns400(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "pr-400")

	body := `{"response":{"id":"x","rawId":"x","type":"public-key","response":{"clientDataJSON":"x","authenticatorData":"x","signature":"x","userHandle":null}}}`
	req := httptest.NewRequest("POST", "/session/passkey-response", strings.NewReader(body))
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.PasskeyResponse()(w, req)

	assertErrorBody(t, w, http.StatusBadRequest, "no pending passkey")
}

func TestPasskeyResponse_InvalidJSON_Returns400AndRestoresState(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "pr-badjson")

	fakePK := &types.WebAuthnPublicKey{RelyingPartID: "whatsapp.com"}
	storePendingPasskey(userID, &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{PublicKey: fakePK},
		CreatedAt: time.Now(),
	})

	req := httptest.NewRequest("POST", "/session/passkey-response", strings.NewReader("NOT_JSON"))
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.PasskeyResponse()(w, req)

	assertErrorBody(t, w, http.StatusBadRequest, "could not decode")

	// State should be restored so the user can retry
	if pk := peekPendingPasskey(userID); pk == nil {
		t.Fatal("state should be restored after decode error")
	}
}

func TestPasskeyResponse_MissingResponseField_Returns400AndRestoresState(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "pr-noresp")

	fakePK := &types.WebAuthnPublicKey{RelyingPartID: "whatsapp.com"}
	storePendingPasskey(userID, &PendingPasskeyState{
		Request:   &events.PairPasskeyRequest{PublicKey: fakePK},
		CreatedAt: time.Now(),
	})

	// Valid JSON but missing the "response" field
	req := httptest.NewRequest("POST", "/session/passkey-response", strings.NewReader("{}"))
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.PasskeyResponse()(w, req)

	assertErrorBody(t, w, http.StatusBadRequest, "missing response")

	// State should be restored
	if pk := peekPendingPasskey(userID); pk == nil {
		t.Fatal("state should be restored after missing response field")
	}
}

// ===================== HTTP handler: PasskeyConfirm =====================

func TestPasskeyConfirm_NoPendingReturns400(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "pc-400")

	req := httptest.NewRequest("POST", "/session/passkey-confirm", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.PasskeyConfirm()(w, req)

	assertErrorBody(t, w, http.StatusBadRequest, "no pending passkey")
}

func TestPasskeyConfirm_StateWithNilClientReturns400(t *testing.T) {
	resetPasskeyMap(t)
	s := makeTestServer(t)
	userID := addTestUserForPasskey(t, s, "pc-nil")

	// State exists but Client is nil
	pendingPasskeyMu.Lock()
	pendingPasskeyRequests[userID] = &PendingPasskeyState{
		Confirmation: &events.PairPasskeyConfirmation{},
		Client:       nil,
		CreatedAt:    time.Now(),
	}
	pendingPasskeyMu.Unlock()

	req := httptest.NewRequest("POST", "/session/passkey-confirm", nil)
	req = mux.SetURLVars(req, map[string]string{"id": userID})
	req = injectUserInfo(req, userID)
	w := httptest.NewRecorder()
	s.PasskeyConfirm()(w, req)

	assertErrorBody(t, w, http.StatusBadRequest, "no pending passkey")

	// State should still exist (peek was used, not consume)
	if pk := peekPendingPasskey(userID); pk == nil {
		t.Fatal("state should still exist after nil-client check")
	}
}

func TestDeletePendingPasskeyForClient(t *testing.T) {
	resetPasskeyMap(t)
	stopped := &whatsmeow.Client{}
	newer := &whatsmeow.Client{}

	// The stopped client's request is dropped.
	storePendingPasskey("pc-1", &PendingPasskeyState{Request: &events.PairPasskeyRequest{}, Client: stopped})
	deletePendingPasskeyForClient("pc-1", stopped)
	if peekPendingPasskey("pc-1") != nil {
		t.Fatal("expected the stopped client's passkey request to be deleted")
	}

	// A request received by a newer client survives the old client's cleanup.
	storePendingPasskey("pc-2", &PendingPasskeyState{Request: &events.PairPasskeyRequest{}, Client: newer})
	deletePendingPasskeyForClient("pc-2", stopped)
	if pk := peekPendingPasskey("pc-2"); pk == nil || pk.Client != newer {
		t.Fatal("expected the newer client's passkey request to survive")
	}

	// No pending request: nothing to do.
	deletePendingPasskeyForClient("pc-3", stopped)
	if peekPendingPasskey("pc-3") != nil {
		t.Fatal("expected no passkey request for pc-3")
	}
}

func TestPasskeyResponseAndConfirmSuccessReturnJSONWithoutPanic(t *testing.T) {
	resetPasskeyMap(t)
	s := &server{}
	dummyClient := &whatsmeow.Client{}

	t.Run("PasskeyResponse success", func(t *testing.T) {
		storePendingPasskey("pk-ok-1", &PendingPasskeyState{
			Request: &events.PairPasskeyRequest{},
			Client:  dummyClient,
		})
		handler := s.passkeyResponseHandler(func(ctx context.Context, client *whatsmeow.Client, resp *types.WebAuthnResponse) error {
			if client != dummyClient || resp == nil {
				t.Fatal("unexpected client or response")
			}
			return nil
		})
		req := httptest.NewRequest(http.MethodPost, "/session/passkey-response", strings.NewReader(`{"response":{}}`))
		req = injectUserInfo(req, "pk-ok-1")
		w := httptest.NewRecorder()
		handler(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		resp := parseResponse(t, w)
		if resp["success"] != true {
			t.Fatalf("expected success=true, got %v", resp)
		}
		data, _ := resp["data"].(map[string]interface{})
		if data["status"] != "passkey_response_sent" {
			t.Fatalf("unexpected data: %#v", resp["data"])
		}
	})

	t.Run("PasskeyConfirm success", func(t *testing.T) {
		storePendingPasskey("pk-ok-2", &PendingPasskeyState{
			Confirmation: &events.PairPasskeyConfirmation{},
			Client:       dummyClient,
		})
		handler := s.passkeyConfirmHandler(func(ctx context.Context, client *whatsmeow.Client) error {
			if client != dummyClient {
				t.Fatal("unexpected client")
			}
			return nil
		})
		req := httptest.NewRequest(http.MethodPost, "/session/passkey-confirm", nil)
		req = injectUserInfo(req, "pk-ok-2")
		w := httptest.NewRecorder()
		handler(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		resp := parseResponse(t, w)
		if resp["success"] != true {
			t.Fatalf("expected success=true, got %v", resp)
		}
		data, _ := resp["data"].(map[string]interface{})
		if data["status"] != "passkey_confirmed" {
			t.Fatalf("unexpected data: %#v", resp["data"])
		}
		if peekPendingPasskey("pk-ok-2") != nil {
			t.Fatal("expected pending passkey state to be cleared after confirm")
		}
	})
}

func TestPasskeyEventTypesAreSupported(t *testing.T) {
	for _, ev := range []string{"PasskeyRequest", "PasskeyConfirmation", "PairPasskeyError"} {
		if !isValidEventType(ev) {
			t.Fatalf("event type %q is not in supportedEventTypes", ev)
		}
	}
}

func TestPasskeyEndToEndResponseThenConfirmationThenConfirm(t *testing.T) {
	resetPasskeyMap(t)
	t.Setenv("WEBHOOK_FORMAT", "json")
	s := makeTestServer(t)

	webhooks := make(chan map[string]interface{}, 8)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
			webhooks <- payload
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	const userID, token = "pk-e2e-user", "pk-e2e-token"
	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id":      userID,
		"Token":   token,
		"Name":    "PasskeyUser",
		"Events":  "PasskeyRequest,PasskeyConfirmation,PairPasskeyError",
		"Webhook": hookSrv.URL,
	}})
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() {
		userinfocache.Delete(token)
		clientManager.DeleteHTTPClient(userID)
	})

	dummyClient := &whatsmeow.Client{}
	mycli := &MyClient{WAClient: dummyClient, userID: userID, token: token, db: s.db, s: s}

	// Step 1: PairPasskeyRequest arrives.
	fakePK := &types.WebAuthnPublicKey{RelyingPartID: "whatsapp.com", Timeout: 600000}
	mycli.myEventHandler(&events.PairPasskeyRequest{PublicKey: fakePK})

	select {
	case ev := <-webhooks:
		if ev["type"] != "PasskeyRequest" {
			t.Fatalf("expected PasskeyRequest webhook, got %v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive PasskeyRequest webhook")
	}

	// Step 2: Frontend sends PasskeyResponse (consumes the request).
	respHandler := s.passkeyResponseHandler(func(ctx context.Context, client *whatsmeow.Client, resp *types.WebAuthnResponse) error {
		if client != dummyClient {
			t.Fatal("unexpected client in PasskeyResponse")
		}
		return nil
	})
	respReq := injectUserInfo(httptest.NewRequest(http.MethodPost, "/session/passkey-response", strings.NewReader(`{"response":{}}`)), userID)
	respRec := httptest.NewRecorder()
	respHandler(respRec, respReq)
	if respRec.Code != http.StatusOK {
		t.Fatalf("PasskeyResponse status = %d, body = %s", respRec.Code, respRec.Body.String())
	}

	// Step 3: WhatsApp sends PairPasskeyConfirmation (SkipHandoffUX=false).
	mycli.myEventHandler(&events.PairPasskeyConfirmation{Code: "1234-5678", SkipHandoffUX: false})

	select {
	case ev := <-webhooks:
		if ev["type"] != "PasskeyConfirmation" || ev["code"] != "1234-5678" {
			t.Fatalf("expected PasskeyConfirmation webhook with code 1234-5678, got %v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive PasskeyConfirmation webhook")
	}

	// GetPasskeyStatus should report passkeyPending=false because the WebAuthn request was already consumed.
	stReq := injectUserInfo(httptest.NewRequest(http.MethodGet, "/session/passkey-status", nil), userID)
	stRec := httptest.NewRecorder()
	s.GetPasskeyStatus()(stRec, stReq)
	if data := getData(t, stRec); data["passkeyPending"] != false || data["confirmationCode"] != "1234-5678" {
		t.Fatal("status did not distinguish the confirmation stage")
	}

	// Step 4: Frontend calls PasskeyConfirm — must succeed instead of 400!
	confirmHandler := s.passkeyConfirmHandler(func(ctx context.Context, client *whatsmeow.Client) error {
		if client != dummyClient {
			t.Fatal("unexpected client in PasskeyConfirm")
		}
		return nil
	})
	confirmReq := injectUserInfo(httptest.NewRequest(http.MethodPost, "/session/passkey-confirm", nil), userID)
	confirmRec := httptest.NewRecorder()
	confirmHandler(confirmRec, confirmReq)
	if confirmRec.Code != http.StatusOK {
		t.Fatalf("PasskeyConfirm status = %d, want 200 (%s)", confirmRec.Code, confirmRec.Body.String())
	}
	if peekPendingPasskey(userID) != nil {
		t.Fatal("expected pending passkey state to be cleared after PasskeyConfirm")
	}
}

func TestPasskeyConfirmationSkipHandoffUXSuppressesWebhookAndClearsState(t *testing.T) {
	resetPasskeyMap(t)
	t.Setenv("WEBHOOK_FORMAT", "json")
	s := makeTestServer(t)

	webhooks := make(chan map[string]interface{}, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
			webhooks <- payload
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	const userID, token = "pk-skip-ux-user", "pk-skip-ux-token"
	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id":      userID,
		"Token":   token,
		"Name":    "SkipUXUser",
		"Events":  "All",
		"Webhook": hookSrv.URL,
	}})
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() {
		userinfocache.Delete(token)
		clientManager.DeleteHTTPClient(userID)
	})

	dummyClient := &whatsmeow.Client{}
	storePendingPasskey(userID, &PendingPasskeyState{Request: &events.PairPasskeyRequest{}, Client: dummyClient})
	mycli := &MyClient{WAClient: dummyClient, userID: userID, token: token, db: s.db, s: s}

	mycli.myEventHandler(&events.PairPasskeyConfirmation{Code: "9999", SkipHandoffUX: true})

	if peekPendingPasskey(userID) != nil {
		t.Fatal("expected SkipHandoffUX confirmation to clear pending passkey state")
	}
	select {
	case ev := <-webhooks:
		t.Fatalf("unexpected webhook emitted for SkipHandoffUX=true: %v", ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestPasskeyPhaseIsolation(t *testing.T) {
	resetPasskeyMap(t)
	s := &server{}
	const id = "passkey-phase"
	client := &whatsmeow.Client{}
	request := &PendingPasskeyState{Client: client, Request: &events.PairPasskeyRequest{}}
	confirmation := &PendingPasskeyState{Client: client, Confirmation: &events.PairPasskeyConfirmation{Code: "fixture"}}
	post := func(handler http.HandlerFunc, body string) int {
		w := httptest.NewRecorder()
		handler(w, injectUserInfo(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), id))
		return w.Code
	}
	reject := s.passkeyConfirmHandler(func(context.Context, *whatsmeow.Client) error { t.Error("unexpected confirmation sent"); return nil })
	storePendingPasskey(id, request)
	if post(reject, "") != 400 || peekPendingPasskey(id) != request {
		t.Error("premature confirmation consumed a request")
	}
	storePendingPasskey(id, confirmation)
	if post(s.PasskeyResponse(), `{"response":{}}`) != 400 || peekPendingPasskey(id) != confirmation {
		t.Error("response retry discarded the confirmation")
	}
	storePendingPasskey(id, confirmation)
	if post(reject, `{"code":"outdated"}`) != 400 || peekPendingPasskey(id) != confirmation {
		t.Error("accepted a stale code")
	}
	storePendingPasskey(id, confirmation)
	fail := s.passkeyConfirmHandler(func(context.Context, *whatsmeow.Client) error { return context.DeadlineExceeded })
	if post(fail, "") != 500 || peekPendingPasskey(id) != confirmation {
		t.Error("failed confirmation cannot be retried")
	}
	confirm := s.passkeyConfirmHandler(func(context.Context, *whatsmeow.Client) error {
		if post(reject, "") != 400 {
			t.Error("duplicate confirmation accepted")
		}
		storePendingPasskey(id, request)
		return nil
	})
	if post(confirm, `{"code":"fixture"}`) != 200 || peekPendingPasskey(id) != request {
		t.Error("confirmation removed a newer request")
	}
}
