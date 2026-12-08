package main

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuthAliceLoadsHmacKeyEncryptedIntoCache(t *testing.T) {
	s := makeTestServer(t)

	prevEncKey := *globalEncryptionKey
	*globalEncryptionKey = "0123456789abcdef0123456789abcdef"
	t.Cleanup(func() { *globalEncryptionKey = prevEncKey })

	const (
		tokWithHmac    = "authalice-hmac-user-token"
		tokWithoutHmac = "authalice-nohmac-user-token"
		plainSecret    = "super-secret-hmac-key-at-least-32-chars"
	)
	t.Cleanup(func() {
		userinfocache.Delete(tokWithHmac)
		userinfocache.Delete(tokWithoutHmac)
	})

	// Create a user with an HMAC key via AddUser (does not populate userinfocache).
	createReq := httptest.NewRequest(
		http.MethodPost,
		"/admin/users",
		bytes.NewBufferString(`{"name":"HmacUser","token":"`+tokWithHmac+`","hmacKey":"`+plainSecret+`"}`),
	)
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser(with hmac): expected 201, got %d (%s)", createRec.Code, createRec.Body.String())
	}

	// Create a user without an HMAC key (NULL hmac_key in DB).
	noHmacReq := httptest.NewRequest(
		http.MethodPost,
		"/admin/users",
		bytes.NewBufferString(`{"name":"NoHmacUser","token":"`+tokWithoutHmac+`"}`),
	)
	noHmacRec := httptest.NewRecorder()
	s.AddUser()(noHmacRec, noHmacReq)
	if noHmacRec.Code != http.StatusCreated {
		t.Fatalf("AddUser(no hmac): expected 201, got %d (%s)", noHmacRec.Code, noHmacRec.Body.String())
	}

	var gotValues Values
	protected := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotValues = r.Context().Value("userinfo").(Values)
		w.WriteHeader(http.StatusOK)
	}))

	// Cache-miss authentication for user with HMAC key must populate HmacKeyEncrypted.
	req := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	req.Header.Set("token", tokWithHmac)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authalice(with hmac): expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if gotValues.Get("HasHmac") != "true" {
		t.Fatalf("expected HasHmac=true, got %q", gotValues.Get("HasHmac"))
	}
	encB64 := gotValues.Get("HmacKeyEncrypted")
	if encB64 == "" {
		t.Fatal("expected HmacKeyEncrypted to be populated on cache miss, got empty string")
	}
	rawEnc, err := base64.StdEncoding.DecodeString(encB64)
	if err != nil {
		t.Fatalf("base64 decode HmacKeyEncrypted: %v", err)
	}
	decrypted, err := decryptHMACKey(rawEnc)
	if err != nil {
		t.Fatalf("decryptHMACKey: %v", err)
	}
	if decrypted != plainSecret {
		t.Fatalf("decrypted HMAC key mismatch: got %q, want %q", decrypted, plainSecret)
	}

	// Verify cached copy also has HmacKeyEncrypted.
	cached, found := userinfocache.Get(tokWithHmac)
	if !found || cached.(Values).Get("HmacKeyEncrypted") != encB64 {
		t.Fatalf("userinfocache missing HmacKeyEncrypted: found=%v", found)
	}

	// Cache-miss authentication for user without HMAC key must succeed with empty HmacKeyEncrypted.
	req2 := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	req2.Header.Set("token", tokWithoutHmac)
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("authalice(no hmac): expected 200, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	if gotValues.Get("HasHmac") != "false" || gotValues.Get("HmacKeyEncrypted") != "" {
		t.Fatalf("expected HasHmac=false and empty HmacKeyEncrypted, got HasHmac=%q enc=%q",
			gotValues.Get("HasHmac"), gotValues.Get("HmacKeyEncrypted"))
	}
}
