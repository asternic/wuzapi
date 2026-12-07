package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/justinas/alice"
	"github.com/rs/zerolog"
)

func TestRedactTokenInURL(t *testing.T) {
	t.Run("redacts token and preserves other params", func(t *testing.T) {
		u, err := url.Parse("/session/status?token=secret123&foo=bar")
		if err != nil {
			t.Fatal(err)
		}
		got := redactTokenInURL(u)
		if strings.Contains(got, "secret123") {
			t.Fatalf("token leaked in %q", got)
		}
		parsed, err := url.Parse(got)
		if err != nil {
			t.Fatalf("redacted URL failed to parse: %v", err)
		}
		if parsed.Query().Get("token") != "REDACTED" {
			t.Errorf("token = %q, want REDACTED", parsed.Query().Get("token"))
		}
		if parsed.Query().Get("foo") != "bar" {
			t.Errorf("foo = %q, want bar", parsed.Query().Get("foo"))
		}
	})

	t.Run("redacts repeated and mixed-case token params", func(t *testing.T) {
		u, _ := url.Parse("/session/status?token=&token=secret-second&Token=secret-upper&keep=1")
		got := redactTokenInURL(u)
		if strings.Contains(got, "secret-second") || strings.Contains(got, "secret-upper") {
			t.Fatalf("token leaked in %q", got)
		}
		if !strings.Contains(got, "keep=1") {
			t.Errorf("non-token param lost in %q", got)
		}
	})

	t.Run("leaves URLs without token unchanged", func(t *testing.T) {
		u, _ := url.Parse("/user/contacts?foo=bar&baz=1")
		if got := redactTokenInURL(u); got != "/user/contacts?foo=bar&baz=1" {
			t.Errorf("got %q, want unchanged", got)
		}
	})

	t.Run("nil URL returns empty string", func(t *testing.T) {
		if got := redactTokenInURL(nil); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("malformed referer still redacts token", func(t *testing.T) {
		got := redactTokenInRawURL("://bad url/login/?token=secret-bad&x=1")
		if strings.Contains(got, "secret-bad") {
			t.Fatalf("token leaked in malformed URL: %q", got)
		}
		if got != "REDACTED" {
			t.Errorf("expected malformed URL to be hidden entirely, got %q", got)
		}
	})
}

func TestAccessLogRedactsMalformedURLs(t *testing.T) {
	s := makeTestServer(t)
	const querySecret = "malformed-query-token-316"
	const refererSecret = "malformed-referer-token-316"
	if _, err := s.db.Exec("INSERT INTO users (id, name, token) VALUES ('u-316-malformed', 'User316', $1)", querySecret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { userinfocache.Delete(querySecret) })

	cases := []struct {
		name, requestURL, referer string
	}{
		{"referer-invalid-value", "/webhook", "https://example.com/login/?token=" + refererSecret + "%zz"},
		{"referer-semicolon", "/webhook", "https://example.com/login/?token=" + refererSecret + ";tab=qr"},
		{"referer-encoded-key-invalid-path", "/webhook", "https://example.com/%zz?to%6ben=" + refererSecret},
		{"query-invalid-value", "/webhook?token=" + querySecret + "%zz", ""},
		{"query-semicolon", "/webhook?token=" + querySecret + ";tab=qr", ""},
		{"query-encoded-key-invalid-value", "/webhook?to%6ben=" + querySecret + "%zz", ""},
		{"query-partially-parseable", "/webhook?token=" + querySecret + "&other=%zz", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			handler := applyAccessLogMiddleware(alice.New(s.authalice), zerolog.New(&logBuf)).Then(s.GetWebhook())
			req := httptest.NewRequest(http.MethodGet, tc.requestURL, nil)
			// Header auth lets malformed query strings reach the access logger.
			req.Header.Set("token", querySecret)
			req.Header.Set("Referer", tc.referer)
			originalQuery := req.URL.RawQuery
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected auth to succeed, got %d: %s", rec.Code, rec.Body.String())
			}
			logged := logBuf.String()
			if strings.Contains(logged, querySecret) || strings.Contains(logged, refererSecret) {
				t.Fatalf("credential leaked into access log: %s", logged)
			}
			var entry map[string]interface{}
			if err := json.Unmarshal(logBuf.Bytes(), &entry); err != nil {
				t.Fatal(err)
			}
			field := "url"
			if tc.referer != "" {
				field = "referer"
			}
			if entry[field] != "REDACTED" {
				t.Fatalf("expected malformed %s to be hidden entirely, got %v", field, entry[field])
			}
			if req.URL.RawQuery != originalQuery || req.Referer() != tc.referer {
				t.Fatal("redaction modified the request")
			}
		})
	}
}

func TestAccessLogRedactsQueryAndRefererToken(t *testing.T) {
	s := makeTestServer(t)
	const querySecret = "secret-query-token-316"
	const refererSecret = "secret-referer-token-316"
	if _, err := s.db.Exec("INSERT INTO users (id, name, token) VALUES ('u-316', 'User316', $1)", querySecret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { userinfocache.Delete(querySecret) })

	var logBuf bytes.Buffer
	chain := applyAccessLogMiddleware(alice.New(s.authalice), zerolog.New(&logBuf))
	handler := chain.Then(s.GetWebhook())

	req := httptest.NewRequest(http.MethodGet, "/webhook?token="+querySecret+"&foo=bar", nil)
	req.Header.Set("Referer", "https://example.com/login/?token="+refererSecret+"&tab=qr")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	logged := logBuf.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected ?token= auth to succeed with 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logged, "Got API Request") {
		t.Fatalf("expected access log entry, got: %q", logged)
	}
	if strings.Contains(logged, querySecret) {
		t.Errorf("query ?token= secret leaked into access log: %s", logged)
	}
	if strings.Contains(logged, refererSecret) {
		t.Errorf("Referer ?token= secret leaked into access log: %s", logged)
	}
	if strings.Count(logged, "token=REDACTED") < 2 {
		t.Errorf("expected both url and referer to carry token=REDACTED in access log: %s", logged)
	}
	if !strings.Contains(logged, "foo=bar") || !strings.Contains(logged, "tab=qr") {
		t.Errorf("expected non-secret query params preserved in access log: %s", logged)
	}
}
