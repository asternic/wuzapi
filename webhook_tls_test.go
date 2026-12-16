package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-resty/resty/v2"
)

func TestWebhookTLSConfig(t *testing.T) {
	// httptest's TLS server uses a certificate no system root trusts, like a
	// receiver an attacker on the path would present.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	post := func(verify bool) error {
		client := resty.New()
		client.SetTLSClientConfig(webhookTLSConfig(verify))
		_, err := client.R().SetBody(`{}`).Post(srv.URL)
		return err
	}

	if err := post(false); err != nil {
		t.Fatalf("without verification the delivery should succeed, got %v", err)
	}
	if err := post(true); err == nil {
		t.Fatal("with verification an untrusted certificate should be refused")
	}
}
