package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestResolveLinkPreviewURL(t *testing.T) {
	const body = "https://short.example/abc"
	tests := []struct {
		name, override, want string
	}{
		{"empty override keeps body link", "", body},
		{"blank override keeps body link", "   ", body},
		{"https override wins", "https://example.com/preview", "https://example.com/preview"},
		{"http override ignored", "http://example.com/preview", body},
		{"missing host ignored", "https://", body},
		{"port without hostname ignored", "https://:443/card", body},
		{"garbage override ignored", "not a url", body},
		{"non-http scheme ignored", "file:///etc/passwd", body},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveLinkPreviewURL(body, tt.override); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLinkPreviewURLIsOpenGraphSource(t *testing.T) {
	var bodyHits, overrideHits atomic.Int32
	bodyPage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyHits.Add(1)
		fmt.Fprint(w, `<html><head><meta property="og:title" content="Body title"></head></html>`)
	}))
	defer bodyPage.Close()
	overridePage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		overrideHits.Add(1)
		fmt.Fprint(w, `<html><head><meta property="og:title" content="Override title"><meta property="og:description" content="Override description"></head></html>`)
	}))
	defer overridePage.Close()

	previous := globalHTTPClient
	// Both test servers use httptest's own CA, so one client trusting it is enough for each.
	globalHTTPClient = overridePage.Client()
	defer func() { globalHTTPClient = previous }()

	text := "Offer " + bodyPage.URL + "/short"
	matchedText := extractFirstURL(text)
	if matchedText != bodyPage.URL+"/short" {
		t.Fatalf("MatchedText source = %q, want the Body link", matchedText)
	}

	og := getOpenGraphData(context.Background(), resolveLinkPreviewURL(matchedText, overridePage.URL+"/preview"), "link-preview-url-user")
	if og.Title != "Override title" || og.Description != "Override description" {
		t.Fatalf("og = %q / %q, want the override page tags", og.Title, og.Description)
	}
	if overrideHits.Load() != 1 || bodyHits.Load() != 0 {
		t.Fatalf("fetches override=%d body=%d, want 1 and 0", overrideHits.Load(), bodyHits.Load())
	}

	og = getOpenGraphData(context.Background(), resolveLinkPreviewURL(matchedText, "http://insecure.example/x"), "link-preview-url-user")
	if og.Title != "Body title" || bodyHits.Load() != 1 {
		t.Fatalf("invalid override must fall back to the Body link, got title %q, body hits %d", og.Title, bodyHits.Load())
	}
}
