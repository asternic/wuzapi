package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/patrickmn/go-cache"
)

func TestCachedUserInfoConcurrentPatches(t *testing.T) {
	const token = "atomic-cache-test-token"
	snapshot := Values{m: map[string]string{"Id": "atomic-cache-user", "Events": "0", "Webhook": "0"}}
	userinfocache.Set(token, snapshot, cache.NoExpiration)
	t.Cleanup(func() { deleteCachedUserInfo(token) })
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, field := range []string{"Qrcode", "Jid", "Proxy", "History"} {
		wg.Add(1)
		go func(field string) {
			defer wg.Done()
			<-start
			for i := 0; i < 200; i++ {
				updateCachedUserInfo(token, map[string]string{field: strconv.Itoa(i)})
			}
		}(field)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 200; i++ {
			value := strconv.Itoa(i)
			updateCachedUserInfo(token, map[string]string{"Webhook": value, "Events": value})
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1000; i++ {
			current, _ := userinfocache.Get(token)
			v := current.(Values)
			if v.Get("Webhook") != v.Get("Events") {
				t.Error("reader observed a partially applied multi-field patch")
				return
			}
		}
	}()
	close(start)
	wg.Wait()
	current, _ := userinfocache.Get(token)
	for _, field := range []string{"Qrcode", "Jid", "Proxy", "History", "Webhook", "Events"} {
		if current.(Values).Get(field) != "199" {
			t.Errorf("lost concurrent update to %s", field)
		}
	}
	if snapshot.Get("Events") != "0" || snapshot.Get("Qrcode") != "" {
		t.Fatal("a published request snapshot was mutated")
	}
}

func TestCachedUserInfoColdLoadOrdering(t *testing.T) {
	for _, invalidate := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalidate=%t", invalidate), func(t *testing.T) {
			const token, id = "cold-load-test-token", "cold-load-user"
			deleteCachedUserInfo(token)
			t.Cleanup(func() { deleteCachedUserInfo(token) })
			loading, release, loaded := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			go func() {
				defer close(loaded)
				_, _, err := loadCachedUserInfo(token, func() (Values, bool, error) {
					close(loading)
					<-release
					return Values{m: map[string]string{"Id": id, "Events": "old"}}, true, nil
				})
				if err != nil {
					t.Error(err)
				}
			}()
			<-loading
			done, started := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				close(started)
				if invalidate {
					invalidateCachedUserInfo(id)
				} else {
					updateCachedUserInfo(token, map[string]string{"Events": "new"})
				}
			}()
			<-started
			select {
			case <-done:
				t.Fatal("mutation bypassed the in-flight cache fill")
			case <-time.After(20 * time.Millisecond):
			}
			unblock()
			<-loaded
			<-done
			current, found := userinfocache.Get(token)
			if invalidate {
				if found || updateCachedQRCode(token, id, "late-qr") {
					t.Fatal("late cache fill/update resurrected an invalidated account")
				}
			} else if !found || current.(Values).Get("Events") != "new" {
				t.Fatal("cold load overwrote the subsequent field update")
			}
		})
	}
}

func TestWebhookStaleRequestPreservesCurrentCache(t *testing.T) {
	for _, withEvents := range []bool{false, true} {
		t.Run(fmt.Sprintf("events=%t", withEvents), func(t *testing.T) {
			s := makeTestServer(t)
			const id, token = "stale-request-user", "stale-request-test-token"
			seedClientHistory(t, s, id, token, 100)
			t.Cleanup(func() { deleteCachedUserInfo(token) })
			body := `{"webhookurl":"https://example.com/new-hook"}`
			if withEvents {
				body = `{"webhookurl":"https://example.com/new-hook","events":["Message"]}`
			}
			handler := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				old := r.Context().Value("userinfo").(Values)
				// A session updates its state after this request authenticated.
				updateCachedUserInfo(token, map[string]string{"Qrcode": "new-qr", "Jid": "111@lid", "Events": "GroupInfo", "Proxy": "http://proxy.example:8080"})
				s.SetWebhook()(w, r)
				if old.Get("Qrcode") == "new-qr" {
					t.Error("request snapshot changed in place")
				}
			}))
			req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
			req.Header.Set("token", token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			current, _ := userinfocache.Get(token)
			v := current.(Values)
			wantEvents := "GroupInfo"
			if withEvents {
				wantEvents = "Message"
			}
			if v.Get("Qrcode") != "new-qr" || v.Get("Jid") != "111@lid" || v.Get("Proxy") != "http://proxy.example:8080" || v.Get("Events") != wantEvents || v.Get("Webhook") != "https://example.com/new-hook" {
				t.Fatal("stale request overwrote unrelated current fields")
			}
		})
	}
}

func TestCachedAuthorizationRevokedAfterAdminMutation(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotate=%t", rotate), func(t *testing.T) {
			s := makeTestServer(t)
			const id, oldToken, newToken = "revoke-cache-user", "old-cache-test-token", "new-cache-test-token"
			seedClientHistory(t, s, id, oldToken, 100)
			t.Cleanup(func() { invalidateCachedUserInfo(id) })
			if _, found, err := s.cachedUserInfo(context.Background(), oldToken); err != nil || !found {
				t.Fatalf("cache fill: found=%t err=%v", found, err)
			}
			method, body := http.MethodDelete, ""
			if rotate {
				method, body = http.MethodPut, `{"token":"`+newToken+`"}`
			}
			req := httptest.NewRequest(method, "/admin/users/"+id, strings.NewReader(body))
			req.Header.Set("Authorization", "test-admin-token")
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("admin status %d: %s", rec.Code, rec.Body.String())
			}
			if updateCachedQRCode(oldToken, id, "late-qr") {
				t.Fatal("revoked credential was recreated")
			}
			check := func(token string, want int) {
				req := httptest.NewRequest(http.MethodGet, "/webhook", nil)
				req.Header.Set("token", token)
				rec := httptest.NewRecorder()
				s.router.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("authentication status %d, want %d", rec.Code, want)
				}
			}
			check(oldToken, http.StatusUnauthorized)
			if rotate {
				check(newToken, http.StatusOK)
			}
		})
	}
}

func TestCachedUserInfoCanceledLoadDoesNotPopulate(t *testing.T) {
	s := makeTestServer(t)
	const token = "cancel-load-test-token"
	seedClientHistory(t, s, "cancel-load-user", token, 100)
	t.Cleanup(func() { deleteCachedUserInfo(token) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	cancel()
	if _, _, err := s.cachedUserInfo(ctx, token); err == nil {
		t.Fatal("canceled database load succeeded")
	}
	if _, found := userinfocache.Get(token); found {
		t.Fatal("failed load populated cache")
	}
}

func TestCachedUserInfoDatabaseFields(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		const token = "db-cache-test-token"
		t.Cleanup(func() { deleteCachedUserInfo(token) })
		if _, err := db.Exec(db.Rebind(`INSERT INTO users (id,name,token,history,webhook,events,jid,qrcode,s3_enabled,media_delivery,hmac_key)
			VALUES (?,?,?,?,?,?,?,?,true,?,?)`), "db-cache-user", "Test", token, 42,
			"https://example.com/hook", "Message", "111@lid", "fixture-qr", "s3", []byte("encrypted-key-fixture")); err != nil {
			t.Fatal(err)
		}
		s := &server{db: db}
		info, found, err := s.cachedUserInfo(context.Background(), token)
		if err != nil || !found {
			t.Fatalf("load: found=%t err=%v", found, err)
		}
		for key, want := range map[string]string{
			"Id": "db-cache-user", "Name": "Test", "Token": token, "History": "42",
			"Webhook": "https://example.com/hook", "Events": "Message", "Jid": "111@lid",
			"Qrcode": "fixture-qr", "S3Enabled": "true", "MediaDelivery": "s3", "HasHmac": "true",
		} {
			if info.Get(key) != want {
				t.Errorf("database field %s not loaded correctly", key)
			}
		}
		if info.Get("HmacKeyEncrypted") == "" {
			t.Fatal("cache fill lost the encrypted HMAC key")
		}
	})
}
