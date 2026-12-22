package main

import (
	"testing"

	"github.com/patrickmn/go-cache"
)

func TestUpdateCachedQRCodePreservesConcurrentUpdates(t *testing.T) {
	const (
		token = "qr-cache-token"
		jid   = "5511999999999@s.whatsapp.net"
	)
	userinfocache.Delete(token)
	t.Cleanup(func() { userinfocache.Delete(token) })

	// Before the cache is populated, updateCachedQRCode is a safe no-op.
	if updateCachedQRCode(token, "qr-cache-user", "data:image/png;base64,initial") {
		t.Fatal("expected false when token is not yet cached")
	}

	// Cache populated (e.g. during pairing), then receives QR code.
	userinfocache.Set(token, Values{m: map[string]string{
		"Id":      "qr-cache-user",
		"Token":   token,
		"Jid":     "",
		"Webhook": "",
		"Events":  "",
		"Qrcode":  "",
	}}, cache.NoExpiration)

	if !updateCachedQRCode(token, "qr-cache-user", "data:image/png;base64,qr1") {
		t.Fatal("expected true when updating cached QR code")
	}

	// Simulate PairSuccess writing Jid and user updating Webhook/Events mid-pairing.
	cur, _ := userinfocache.Get(token)
	updated := updateUserInfo(cur, "Jid", jid)
	updated = updateUserInfo(updated, "Webhook", "https://hook.example/events")
	updated = updateUserInfo(updated, "Events", "Message")
	userinfocache.Set(token, updated, cache.NoExpiration)

	// QR refresh and subsequent clear on pairing success must preserve all concurrent fields.
	if !updateCachedQRCode(token, "qr-cache-user", "data:image/png;base64,qr2") {
		t.Fatal("expected true on QR refresh")
	}
	if !updateCachedQRCode(token, "qr-cache-user", "") {
		t.Fatal("expected true on QR clear")
	}

	after, ok := userinfocache.Get(token)
	if !ok {
		t.Fatal("userinfocache entry disappeared")
	}
	vals := after.(Values)
	if vals.Get("Qrcode") != "" {
		t.Errorf("Qrcode = %q, want empty", vals.Get("Qrcode"))
	}
	if vals.Get("Jid") != jid {
		t.Errorf("Jid = %q, want %q", vals.Get("Jid"), jid)
	}
	if vals.Get("Webhook") != "https://hook.example/events" {
		t.Errorf("Webhook = %q, want preserved", vals.Get("Webhook"))
	}
	if vals.Get("Events") != "Message" {
		t.Errorf("Events = %q, want preserved", vals.Get("Events"))
	}
}
