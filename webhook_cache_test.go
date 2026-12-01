package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebhookUpdateWithoutEventsPreservesCachedSubscriptions(t *testing.T) {
	s := makeTestServer(t)
	const (
		userID = "wh-cache-user"
		token  = "wh-cache-token"
	)
	if _, err := s.db.Exec(
		"INSERT INTO users (id, name, token, webhook, events) VALUES ($1, 'WHCache', $2, 'https://old.example/hook', 'Message,ReadReceipt')",
		userID, token,
	); err != nil {
		t.Fatal(err)
	}
	userinfocache.Delete(token)
	t.Cleanup(func() { userinfocache.Delete(token) })

	// 1. POST /webhook updating only webhookurl (omitting events) must preserve Events in DB AND userinfocache.
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"webhookurl":"https://new1.example/hook"}`))
	req.Header.Set("token", token)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /webhook status=%d body=%s", rec.Code, rec.Body.String())
	}

	cached, ok := userinfocache.Get(token)
	if !ok {
		t.Fatal("userinfocache missing after POST /webhook")
	}
	if got := cached.(Values).Get("Webhook"); got != "https://new1.example/hook" {
		t.Fatalf("cached Webhook = %q, want https://new1.example/hook", got)
	}
	if got := cached.(Values).Get("Events"); got != "Message,ReadReceipt" {
		t.Errorf("POST /webhook wiped cached Events: got %q, want %q", got, "Message,ReadReceipt")
	}

	// 2. PUT /webhook with active:true updating only webhook (omitting events) must also preserve Events in cache.
	req2 := httptest.NewRequest(http.MethodPut, "/webhook", strings.NewReader(`{"webhook":"https://new2.example/hook","active":true}`))
	req2.Header.Set("token", token)
	rec2 := httptest.NewRecorder()
	s.router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("PUT /webhook active=true status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	cached2, _ := userinfocache.Get(token)
	if got := cached2.(Values).Get("Webhook"); got != "https://new2.example/hook" {
		t.Fatalf("cached Webhook = %q, want https://new2.example/hook", got)
	}
	if got := cached2.(Values).Get("Events"); got != "Message,ReadReceipt" {
		t.Errorf("PUT /webhook active=true wiped cached Events: got %q, want %q", got, "Message,ReadReceipt")
	}

	// 3. PUT /webhook with active:false (omitting events) must clear webhook and events in BOTH DB and cache.
	req3 := httptest.NewRequest(http.MethodPut, "/webhook", strings.NewReader(`{"webhook":"https://new2.example/hook","active":false}`))
	req3.Header.Set("token", token)
	rec3 := httptest.NewRecorder()
	s.router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("PUT /webhook active=false status=%d body=%s", rec3.Code, rec3.Body.String())
	}

	cached3, _ := userinfocache.Get(token)
	if got := cached3.(Values).Get("Webhook"); got != "" {
		t.Errorf("cached Webhook after active=false = %q, want empty", got)
	}
	if got := cached3.(Values).Get("Events"); got != "" {
		t.Errorf("cached Events after active=false = %q, want empty", got)
	}
	var dbWebhook, dbEvents string
	if err := s.db.QueryRow("SELECT webhook, events FROM users WHERE id=$1", userID).Scan(&dbWebhook, &dbEvents); err != nil {
		t.Fatal(err)
	}
	if dbWebhook != "" || dbEvents != "" {
		t.Errorf("DB after active=false: webhook=%q events=%q, want both empty", dbWebhook, dbEvents)
	}

	// 4. Explicit events update still updates both DB and userinfocache.
	req4 := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"webhookurl":"https://new3.example/hook","events":["Message"]}`))
	req4.Header.Set("token", token)
	rec4 := httptest.NewRecorder()
	s.router.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("POST /webhook with events status=%d body=%s", rec4.Code, rec4.Body.String())
	}
	cached4, _ := userinfocache.Get(token)
	if got := cached4.(Values).Get("Events"); got != "Message" {
		t.Errorf("cached Events after explicit update = %q, want Message", got)
	}
	if err := s.db.QueryRow("SELECT webhook, events FROM users WHERE id=$1", userID).Scan(&dbWebhook, &dbEvents); err != nil {
		t.Fatal(err)
	}
	if dbWebhook != "https://new3.example/hook" || dbEvents != "Message" {
		t.Errorf("DB after explicit update: webhook=%q events=%q", dbWebhook, dbEvents)
	}
}
