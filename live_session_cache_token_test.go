package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/gorilla/mux"
	"github.com/jmoiron/sqlx"
)

func TestGetHistoryDisabledDoesNotEvictCachedWebhookAndHMAC(t *testing.T) {
	s := makeTestServer(t)
	prevEncKey := *globalEncryptionKey
	*globalEncryptionKey = "0123456789abcdef0123456789abcdef"
	t.Cleanup(func() { *globalEncryptionKey = prevEncKey })
	const token = "hist-cache-preserve-token"
	const hmacSecret = "0123456789abcdef0123456789abcdef"
	t.Cleanup(func() { deleteCachedUserInfo(token) })

	createBody := `{"name":"HistUser","token":"` + token + `","webhook":"https://example.com/hook","events":"All","hmacKey":"` + hmacSecret + `","history":0}`
	createReq := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(createBody))
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser status = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode AddUser: %v", err)
	}

	info, found, err := s.cachedUserInfo(context.Background(), token)
	if err != nil || !found {
		t.Fatalf("cachedUserInfo: found=%v err=%v", found, err)
	}
	origHmac := info.Get("HmacKeyEncrypted")
	if origHmac == "" {
		t.Fatal("expected HmacKeyEncrypted in cache")
	}

	// GET /chat/history when history=0 must NOT evict userinfocache.
	req := httptest.NewRequest(http.MethodGet, "/chat/history?chat_jid=123@s.whatsapp.net", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", info))
	rec := httptest.NewRecorder()
	s.GetHistory()(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("GetHistory(history=0) status = %d, want 501 (%s)", rec.Code, rec.Body.String())
	}

	cached, ok := userinfocache.Get(token)
	if !ok {
		t.Fatal("GetHistory evicted live session entry from userinfocache")
	}
	vals := cached.(Values)
	if vals.Get("Webhook") != "https://example.com/hook" || vals.Get("HmacKeyEncrypted") != origHmac {
		t.Fatalf("cache lost Webhook/HMAC: webhook=%q hmac_len=%d", vals.Get("Webhook"), len(vals.Get("HmacKeyEncrypted")))
	}

	// If history is enabled in DB out-of-band, GetHistory refreshes History in-place without dropping other fields.
	if _, err := s.db.Exec("UPDATE users SET history = 50 WHERE id = $1", created.Data.ID); err != nil {
		t.Fatalf("update history: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/chat/history?chat_jid=123@s.whatsapp.net", nil)
	req2 = req2.WithContext(context.WithValue(req2.Context(), "userinfo", info))
	rec2 := httptest.NewRecorder()
	s.GetHistory()(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GetHistory(history=50) status = %d, want 200 (%s)", rec2.Code, rec2.Body.String())
	}

	cached2, ok := userinfocache.Get(token)
	if !ok {
		t.Fatal("GetHistory evicted cache after DB refresh")
	}
	vals2 := cached2.(Values)
	if vals2.Get("History") != "50" || vals2.Get("Webhook") != "https://example.com/hook" || vals2.Get("HmacKeyEncrypted") != origHmac {
		t.Fatalf("unexpected cache after refresh: history=%q webhook=%q hmac_present=%v",
			vals2.Get("History"), vals2.Get("Webhook"), vals2.Get("HmacKeyEncrypted") == origHmac)
	}
}

func TestEditUserTokenRotationUpdatesLiveSessionAndDeliversWebhooks(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	s := makeTestServer(t)
	prevEncKey := *globalEncryptionKey
	*globalEncryptionKey = "0123456789abcdef0123456789abcdef"
	t.Cleanup(func() { *globalEncryptionKey = prevEncKey })

	type hookHit struct {
		body string
		sig  string
	}
	hits := make(chan hookHit, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hits <- hookHit{body: string(b), sig: r.Header.Get("x-hmac-signature")}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	const oldToken = "rotate-live-old-token"
	const newToken = "rotate-live-new-token"
	const hmacSecret = "abcdef0123456789abcdef0123456789"
	t.Cleanup(func() {
		deleteCachedUserInfo(oldToken)
		deleteCachedUserInfo(newToken)
		deleteCachedUserInfo("rotate-live-third")
	})

	createBody := `{"name":"RotateUser","token":"` + oldToken + `","webhook":"` + hookSrv.URL + `","events":"All","hmacKey":"` + hmacSecret + `"}`
	createReq := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(createBody))
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser status = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode AddUser: %v", err)
	}
	userID := created.Data.ID

	if _, found, err := s.cachedUserInfo(context.Background(), oldToken); err != nil || !found {
		t.Fatalf("warm cache for oldToken: found=%v err=%v", found, err)
	}

	mycli := &MyClient{userID: userID, token: oldToken, db: s.db, s: s}
	clientManager.SetMyClient(userID, mycli)
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() {
		clientManager.DeleteMyClient(userID)
		clientManager.DeleteHTTPClient(userID)
	})

	// Rotate the user's token via EditUser while the session is live.
	editReq := httptest.NewRequest(http.MethodPut, "/admin/users/"+userID, bytes.NewBufferString(`{"token":"`+newToken+`"}`))
	editReq = mux.SetURLVars(editReq, map[string]string{"id": userID})
	editRec := httptest.NewRecorder()
	s.EditUser()(editRec, editReq)
	if editRec.Code != http.StatusOK {
		t.Fatalf("EditUser(rotate token) status = %d: %s", editRec.Code, editRec.Body.String())
	}

	// Without any HTTP request warming the cache, a live event must still deliver with HMAC.
	sendEventWithWebHook(mycli, map[string]interface{}{"type": "Connected", "event": "alive"}, "")

	select {
	case hit := <-hits:
		if hit.sig == "" {
			t.Fatalf("expected X-Hmac-Signature header after token rotation, got empty (body=%s)", hit.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook was not delivered after live token rotation")
	}
	info, ok := mycli.currentUserInfo()
	if !ok {
		t.Fatal("missing initial settings")
	}
	key, err := base64.StdEncoding.DecodeString(info.Get("HmacKeyEncrypted"))
	if err != nil || len(key) == 0 {
		t.Fatal("missing initial key")
	}
	rotate := rotateOnMarshal(func() {
		if code := rotateSessionToken(s, userID, "rotate-live-third"); code != http.StatusOK {
			t.Fatalf("rotation status %d", code)
		}
		if _, err := s.db.Exec("UPDATE users SET name='Changed',webhook='',events='',hmac_key=NULL WHERE id=$1", userID); err != nil {
			t.Fatal(err)
		}
	})
	sendEventWithWebHook(mycli, map[string]interface{}{"type": "Connected", "event": rotate}, "")
	select {
	case hit := <-hits:
		want, err := generateHmacSignature([]byte(hit.body), key)
		if err != nil || hit.sig != want || !strings.Contains(hit.body, `"instanceName":"RotateUser"`) {
			t.Fatal("webhook mixed settings from different rotations")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event lost during rotation")
	}
}

func rotateSessionToken(s *server, id, token string) int {
	req := httptest.NewRequest(http.MethodPut, "/admin/users/"+id, bytes.NewBufferString(`{"token":"`+token+`"}`))
	rec := httptest.NewRecorder()
	s.EditUser()(rec, mux.SetURLVars(req, map[string]string{"id": id}))
	return rec.Code
}

func TestLiveSessionRejectsReassignedToken(t *testing.T) {
	s := makeTestServer(t)
	const token = "reassigned-test"
	t.Cleanup(func() { deleteCachedUserInfo(token) })
	_, err := s.db.Exec("INSERT INTO users(id,name,token,webhook,events) VALUES('other','Other',$1,'https://example.org/other','All')", token)
	if err != nil {
		t.Fatal(err)
	}
	stale := &MyClient{userID: "original", token: token, s: s, db: s.db}
	for _, phase := range []string{"cold", "warm"} {
		if _, ok := stale.currentUserInfo(); ok {
			t.Fatalf("%s lookup returned another user's settings", phase)
		}
		owner, ok, err := s.cachedUserInfo(context.Background(), token)
		if err != nil || !ok || owner.Get("Id") != "other" {
			t.Fatal("expected cache owned by other user")
		}
		if updateCachedQRCode(token, stale.userID, "late-update") {
			t.Fatal("stale session changed another user's QR")
		}
	}
}

func TestLiveSessionRegistrationAfterRotation(t *testing.T) {
	s := makeTestServer(t)
	const id = "late-registration"
	const old = "late-registration-old"
	const next = "late-registration-next"
	t.Cleanup(func() { clientManager.DeleteMyClient(id); deleteCachedUserInfo(old); deleteCachedUserInfo(next) })
	if _, err := s.db.Exec("INSERT INTO users(id,name,token) VALUES($1,'Original',$2)", id, old); err != nil {
		t.Fatal(err)
	}
	c := &MyClient{userID: id, token: old, s: s, db: s.db}
	if code := rotateSessionToken(s, id, next); code != http.StatusOK {
		t.Fatalf("rotation status %d", code)
	}
	if _, err := s.db.Exec("INSERT INTO users(id,name,token) VALUES('other','Other',$1)", old); err != nil {
		t.Fatal(err)
	}
	if err := s.registerLiveClient(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	info, ok := c.currentUserInfo()
	if !ok || info.Get("Id") != id || c.getToken() != next || clientManager.GetMyClient(id) != c {
		t.Fatal("registration did not use the committed token")
	}
}

func TestConcurrentLiveSessionRotations(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		if db.DriverName() == "sqlite" {
			db.SetMaxOpenConns(1)
		}
		s := &server{db: db}
		const id = "concurrent-rotation"
		if _, err := s.db.Exec("INSERT INTO users(id,name,token) VALUES($1,'Original','rotation-start')", id); err != nil {
			t.Fatal(err)
		}
		c := &MyClient{userID: id, s: s, db: s.db}
		if err := s.registerLiveClient(context.Background(), c); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { clientManager.DeleteMyClient(id); invalidateCachedUserInfo(id) })
		for round := range 8 {
			start := make(chan struct{})
			results := make(chan int, 4)
			for i := range cap(results) {
				go func() {
					<-start
					results <- rotateSessionToken(s, id, fmt.Sprintf("rotation-%d-%d", round, i))
				}()
			}
			close(start)
			for range cap(results) {
				if status := <-results; status != http.StatusOK {
					t.Errorf("rotation status %d", status)
				}
			}
			var committed string
			if err := s.db.Get(&committed, "SELECT token FROM users WHERE id=$1", id); err != nil {
				t.Fatal(err)
			}
			info, ok := c.currentUserInfo()
			if !ok || info.Get("Id") != id || c.getToken() != committed || info.Get("Token") != committed {
				t.Fatal("session and committed credential diverged")
			}
		}
	})
}

// Rotate after subscription and URL selection, before signing the payload.
type rotateOnMarshal func()

func (rotate rotateOnMarshal) MarshalJSON() ([]byte, error) {
	rotate()
	return []byte(`"alive"`), nil
}
