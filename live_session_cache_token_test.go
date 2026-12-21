package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/gorilla/mux"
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
}
