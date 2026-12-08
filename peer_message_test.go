package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestRequestHistorySyncDoesNotPanicWhenNotLoggedIn(t *testing.T) {
	s := makeTestServer(t)
	userID := "history-sync-unpaired-user"
	client := &whatsmeow.Client{Store: &store.Device{}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() {
		clientManager.DeleteWhatsmeowClient(userID)
		lastMessageCache.Delete(userID)
	})

	req := httptest.NewRequest(http.MethodGet, "/session/history?count=10", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{map[string]string{
		"Id":    userID,
		"Token": "tok-unpaired",
	}}))
	rec := httptest.NewRecorder()

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("RequestHistorySync panicked on unpaired client: %v", r)
		}
	}()

	s.RequestHistorySync()(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when client is not logged in, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("not logged in")) {
		t.Fatalf("expected 'not logged in' error, got: %s", rec.Body.String())
	}
}

func TestRequestHistorySyncClonesCacheAndTargetsOwnPrimaryDevice(t *testing.T) {
	s := makeTestServer(t)
	userID := "history-sync-cache-immut-user"
	ownAD := types.JID{User: "5511000000000", Device: 5, Server: types.DefaultUserServer}
	client := &whatsmeow.Client{Store: &store.Device{ID: &ownAD}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() {
		clientManager.DeleteWhatsmeowClient(userID)
		lastMessageCache.Delete(userID)
	})

	var capturedTo types.JID
	var capturedExtra []whatsmeow.SendRequestExtra
	prevSender := sendPeerMessageWithRecovery
	sendPeerMessageWithRecovery = func(uid string, c messageSender, ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		capturedTo = to
		capturedExtra = extra
		return whatsmeow.SendResponse{ID: "REQ-HIST-1", Timestamp: time.Unix(1700000001, 0)}, nil
	}
	t.Cleanup(func() { sendPeerMessageWithRecovery = prevSender })

	origChat := types.NewJID("5511888888888", types.DefaultUserServer)
	origTS := time.UnixMilli(1600000000000)
	cached := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     origChat,
			IsFromMe: false,
		},
		ID:        "ORIG-MSG-1",
		Timestamp: origTS,
	}
	lastMessageCache.Set(userID, cached, cache.DefaultExpiration)

	req := httptest.NewRequest(
		http.MethodGet,
		"/session/history?count=5&chat_jid=5511999999999@s.whatsapp.net&oldest_msg_id=OVERRIDE-2&oldest_msg_from_me=true&oldest_msg_timestamp=1700000000000",
		nil,
	)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{map[string]string{
		"Id":    userID,
		"Token": "tok-immut",
	}}))
	rec := httptest.NewRecorder()
	s.RequestHistorySync()(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if capturedTo != ownAD.ToNonAD() {
		t.Fatalf("expected peer target %s, got %s", ownAD.ToNonAD(), capturedTo)
	}
	if len(capturedExtra) != 1 || !capturedExtra[0].Peer {
		t.Fatalf("expected Peer: true extra, got %+v", capturedExtra)
	}
	if cached.Chat != origChat || cached.ID != "ORIG-MSG-1" || cached.IsFromMe != false || !cached.Timestamp.Equal(origTS) {
		t.Fatalf("lastMessageCache entry was mutated in place: %+v", cached)
	}
}

func TestRequestUnavailableMessageGuardsUnpairedClient(t *testing.T) {
	s := makeTestServer(t)
	userID := "unavail-unpaired-user"
	client := &whatsmeow.Client{Store: &store.Device{}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() {
		clientManager.DeleteWhatsmeowClient(userID)
	})

	body := `{"chat":"120363123456789012@g.us","sender":"5511999999999@s.whatsapp.net","id":"MSG123"}`
	req := httptest.NewRequest(http.MethodPost, "/chat/request-unavailable-message", bytes.NewBufferString(body))
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{map[string]string{
		"Id":    userID,
		"Token": "tok-unavail-unpaired",
	}}))
	rec := httptest.NewRecorder()
	s.RequestUnavailableMessage()(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("not logged in")) {
		t.Fatalf("expected 'not logged in' error before sending, got: %s", rec.Body.String())
	}
}

func TestRequestUnavailableMessageTargetsOwnPrimaryDevice(t *testing.T) {
	s := makeTestServer(t)
	userID := "unavail-peer-target-user"
	ownAD := types.JID{User: "5511000000000", Device: 3, Server: types.DefaultUserServer}
	client := &whatsmeow.Client{Store: &store.Device{ID: &ownAD}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() {
		clientManager.DeleteWhatsmeowClient(userID)
	})

	var capturedTo types.JID
	var capturedMsg *waE2E.Message
	var capturedExtra []whatsmeow.SendRequestExtra
	prevSender := sendPeerMessageWithRecovery
	sendPeerMessageWithRecovery = func(uid string, c messageSender, ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		capturedTo = to
		capturedMsg = msg
		capturedExtra = extra
		return whatsmeow.SendResponse{ID: "REQ-UNAVAIL-1", Timestamp: time.Unix(1700000002, 0)}, nil
	}
	t.Cleanup(func() { sendPeerMessageWithRecovery = prevSender })

	body := `{"chat":"120363123456789012@g.us","sender":"5511999999999@s.whatsapp.net","id":"MSG123"}`
	req := httptest.NewRequest(http.MethodPost, "/chat/request-unavailable-message", bytes.NewBufferString(body))
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{map[string]string{
		"Id":    userID,
		"Token": "tok-unavail-peer",
	}}))
	rec := httptest.NewRecorder()
	s.RequestUnavailableMessage()(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if capturedTo != ownAD.ToNonAD() {
		t.Fatalf("expected peer request to target own primary JID %s, got %s", ownAD.ToNonAD(), capturedTo)
	}
	if len(capturedExtra) != 1 || !capturedExtra[0].Peer {
		t.Fatalf("expected Peer: true extra, got %+v", capturedExtra)
	}
	if capturedMsg == nil || capturedMsg.GetProtocolMessage() == nil {
		t.Fatalf("expected protocol message payload, got %+v", capturedMsg)
	}
	var env map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	data := env["data"].(map[string]interface{})
	if data["request_id"] != "REQ-UNAVAIL-1" {
		t.Fatalf("unexpected request_id: %v", data["request_id"])
	}
}
