package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

type blockingReadCloser struct {
	startedOnce sync.Once
	started     chan struct{}
	r           io.ReadCloser
}

func (b *blockingReadCloser) Read(p []byte) (int, error) {
	b.startedOnce.Do(func() { close(b.started) })
	return b.r.Read(p)
}

func (b *blockingReadCloser) Close() error {
	return b.r.Close()
}

func TestSetProxyDoesNotHoldProxyPoolLockWhileReadingBody(t *testing.T) {
	s := makeTestServer(t)
	const userID = "proxy-slow-body-user"
	const token = "proxy-slow-body-token"
	insertPoolTestUser(t, s, userID, "")
	t.Cleanup(func() { deleteCachedUserInfo(token) })

	pr, pw := io.Pipe()
	body := &blockingReadCloser{started: make(chan struct{}), r: pr}
	info := Values{m: map[string]string{"Id": userID, "Token": token}}
	req := httptest.NewRequest(http.MethodPost, "/session/proxy", body)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", info))
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.SetProxy()(rec, req)
	}()

	select {
	case <-body.started:
	case <-time.After(2 * time.Second):
		pw.Close()
		t.Fatal("SetProxy never began reading request body")
	}

	acquired := make(chan struct{})
	go func() {
		proxyPoolMu.Lock()
		proxyPoolMu.Unlock()
		close(acquired)
	}()

	select {
	case <-acquired:
	case <-time.After(200 * time.Millisecond):
		pw.Close()
		<-done
		t.Fatal("SetProxy held proxyPoolMu while reading r.Body")
	}

	_, _ = pw.Write([]byte(`{"enable":false}`))
	_ = pw.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SetProxy did not finish after body closed")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("SetProxy status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
}

func TestGetStatusMasksProxyCredentialsAndAvoidsCacheDrift(t *testing.T) {
	s := makeTestServer(t)
	const userID = "status-proxy-mask-user"
	const token = "status-proxy-mask-token"
	const rawProxy = "socks5://pooluser:supersecret@10.0.0.1:1080"
	const wantMasked = "socks5://pooluser:xxxxx@10.0.0.1:1080"

	insertPoolTestUser(t, s, userID, rawProxy)
	insertPoolTestEntry(t, s, "p-mask", rawProxy, 2, true)
	if _, err := s.db.Exec("UPDATE users SET proxy_pool_id = 'p-mask' WHERE id = $1", userID); err != nil {
		t.Fatalf("set proxy_pool_id: %v", err)
	}
	t.Cleanup(func() { deleteCachedUserInfo(token) })

	// Deliberately pass stale/unmasked Proxy in userInfo to verify GetStatus uses masked DB value.
	info := Values{m: map[string]string{
		"Id":      userID,
		"Name":    "MaskUser",
		"Token":   token,
		"Proxy":   "socks5://stale:oldsecret@10.0.0.9:1080",
		"History": "0",
	}}
	req := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", info))
	rec := httptest.NewRecorder()
	s.GetStatus()(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GetStatus status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "supersecret") || strings.Contains(rec.Body.String(), "oldsecret") {
		t.Fatalf("GetStatus leaked raw proxy password in response: %s", rec.Body.String())
	}

	var resp struct {
		Data struct {
			ProxyURL    string `json:"proxy_url"`
			ProxyConfig struct {
				Enabled  bool   `json:"enabled"`
				ProxyURL string `json:"proxy_url"`
			} `json:"proxy_config"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Data.ProxyURL != wantMasked {
		t.Fatalf("proxy_url = %q, want %q", resp.Data.ProxyURL, wantMasked)
	}
	if !resp.Data.ProxyConfig.Enabled || resp.Data.ProxyConfig.ProxyURL != wantMasked {
		t.Fatalf("proxy_config = %+v, want enabled=true proxy_url=%q", resp.Data.ProxyConfig, wantMasked)
	}
}

func TestSetProxyPreservesCredentialsAndPool(t *testing.T) {
	const original = "socks5://fixture:test-only@192.0.2.1:1080"
	const replacement = "http://fixture:new-test-only@192.0.2.2:8080"
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		s := &server{db: db}
		for _, tc := range []struct {
			name, current, pool, payload string
			status                       int
			wantURL, wantPool            string
			wantWebhook                  bool
		}{
			{"explicit proxy", original, "", `{"enable":true,"webhook_use_proxy":false}`, 200, original, "", false},
			{"pool proxy", original, "pool", `{"enable":true,"webhook_use_proxy":false}`, 200, original, "pool", false},
			{"blank field", original, "pool", `{"enable":true,"proxy_url":""}`, 200, original, "pool", true},
			{"status round trip", original, "pool", `{"enable":true,"proxy_url":"` + maskProxyURL(original) + `","webhook_use_proxy":false}`, 200, original, "pool", false},
			{"stale mask", original, "pool", `{"enable":true,"proxy_url":"` + maskProxyURL(replacement) + `"}`, 400, original, "pool", true},
			{"no current proxy", "", "", `{"enable":true,"webhook_use_proxy":false}`, 400, "", "", true},
			{"replace proxy", original, "pool", `{"enable":true,"proxy_url":"` + replacement + `"}`, 200, replacement, "", true},
			{"missing enable", original, "pool", `{"webhook_use_proxy":false}`, 400, original, "pool", true},
			{"no credentials", "", "", `{"enable":true,"proxy_url":"http://192.0.2.3:8080"}`, 200, "http://192.0.2.3:8080", "", true},
			{"disable proxy", original, "pool", `{"enable":false}`, 200, "", "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Cleanup(func() { db.MustExec("DELETE FROM users"); db.MustExec("DELETE FROM proxy_pool") })
				const id = "proxy-settings-fixture"
				const token = "token-" + id
				t.Cleanup(func() { deleteCachedUserInfo(token) })
				insertPoolTestUser(t, s, id, tc.current)
				if tc.pool != "" {
					insertPoolTestEntry(t, s, tc.pool, tc.current, 2, true)
					s.db.MustExec("UPDATE users SET proxy_pool_id=$1 WHERE id=$2", tc.pool, id)
				}
				s.db.MustExec("UPDATE users SET webhook_use_proxy=true WHERE id=$1", id)
				info := Values{m: map[string]string{"Id": id, "Token": token, "Proxy": "stale"}}
				req := httptest.NewRequest(http.MethodPost, "/session/proxy", strings.NewReader(tc.payload))
				rec := httptest.NewRecorder()
				s.SetProxy()(rec, req.WithContext(context.WithValue(req.Context(), "userinfo", info)))
				if rec.Code != tc.status {
					t.Errorf("status %d, want %d", rec.Code, tc.status)
				}
				if strings.Contains(rec.Body.String(), "test-only") {
					t.Error("response exposed a proxy password")
				}
				if proxy, pool := userPoolState(t, s, id); proxy != tc.wantURL || pool != tc.wantPool {
					t.Errorf("proxy matches=%t, pool=%q, want pool=%q", proxy == tc.wantURL, pool, tc.wantPool)
				}
				var webhook bool
				if err := s.db.Get(&webhook, "SELECT webhook_use_proxy FROM users WHERE id=$1", id); err != nil {
					t.Fatal(err)
				}
				if webhook != tc.wantWebhook {
					t.Errorf("webhook_use_proxy=%t, want %t", webhook, tc.wantWebhook)
				}
			})
		}
	})
}
