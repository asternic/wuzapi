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
