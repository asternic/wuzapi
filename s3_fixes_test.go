package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gorilla/mux"
	"github.com/patrickmn/go-cache"
)

func TestS3ManagerGetPublicURL(t *testing.T) {
	cases := []struct {
		name string
		cfg  S3Config
		key  string
		want string
	}{
		{
			name: "aws default virtual hosted with empty endpoint",
			cfg: S3Config{
				Enabled:   true,
				Region:    "us-east-1",
				Bucket:    "my-bucket",
				PathStyle: false,
			},
			key:  "users/u1/file.jpg",
			want: "https://my-bucket.s3.us-east-1.amazonaws.com/users/u1/file.jpg",
		},
		{
			name: "aws path style with empty endpoint",
			cfg: S3Config{
				Enabled:   true,
				Region:    "eu-west-1",
				Bucket:    "my-bucket",
				PathStyle: true,
			},
			key:  "users/u1/file.jpg",
			want: "https://s3.eu-west-1.amazonaws.com/my-bucket/users/u1/file.jpg",
		},
		{
			name: "custom https endpoint with trailing slash virtual hosted",
			cfg: S3Config{
				Enabled:   true,
				Endpoint:  "https://nyc3.digitaloceanspaces.com/",
				Region:    "nyc3",
				Bucket:    "my-bucket",
				PathStyle: false,
			},
			key:  "users/u1/file.jpg",
			want: "https://my-bucket.nyc3.digitaloceanspaces.com/users/u1/file.jpg",
		},
		{
			name: "custom http endpoint with trailing slash virtual hosted",
			cfg: S3Config{
				Enabled:   true,
				Endpoint:  "http://minio:9000/",
				Region:    "us-east-1",
				Bucket:    "my-bucket",
				PathStyle: false,
			},
			key:  "users/u1/file.jpg",
			want: "http://my-bucket.minio:9000/users/u1/file.jpg",
		},
		{
			name: "custom path style endpoint with trailing slash",
			cfg: S3Config{
				Enabled:   true,
				Endpoint:  "https://s3.internal:9000/",
				Region:    "us-east-1",
				Bucket:    "my-bucket",
				PathStyle: true,
			},
			key:  "users/u1/file.jpg",
			want: "https://s3.internal:9000/my-bucket/users/u1/file.jpg",
		},
		{
			name: "custom public url overrides endpoint",
			cfg: S3Config{
				Enabled:   true,
				Endpoint:  "https://s3.internal:9000",
				Bucket:    "my-bucket",
				PublicURL: "https://cdn.example.com/",
				PathStyle: true,
			},
			key:  "users/u1/file.jpg",
			want: "https://cdn.example.com/my-bucket/users/u1/file.jpg",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &S3Manager{
				clients: map[string]*s3.Client{"u1": {}},
				configs: map[string]*S3Config{"u1": &tc.cfg},
			}
			got := mgr.GetPublicURL("u1", tc.key)
			if got != tc.want {
				t.Fatalf("GetPublicURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeleteS3ConfigUpdatesUserInfoCache(t *testing.T) {
	s := makeTestServer(t)
	tok := "s3-delete-cache-token"
	t.Cleanup(func() {
		userinfocache.Delete(tok)
	})

	createReq := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(`{"name":"S3DelUser","token":"`+tok+`"}`))
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser: got %d (%s)", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode AddUser: %v", err)
	}
	userID := createResp.Data.ID
	t.Cleanup(func() { GetS3Manager().RemoveClient(userID) })

	userinfocache.Set(tok, Values{map[string]string{
		"Id":            userID,
		"Name":          "S3DelUser",
		"Token":         tok,
		"S3Enabled":     "true",
		"S3Bucket":      "old-bucket",
		"S3AccessKey":   "old-key",
		"S3SecretKey":   "old-secret",
		"MediaDelivery": "s3",
	}}, cache.NoExpiration)

	delReq := httptest.NewRequest(http.MethodDelete, "/session/s3/config", nil)
	cached, _ := userinfocache.Get(tok)
	delReq = delReq.WithContext(context.WithValue(delReq.Context(), "userinfo", cached))
	delRec := httptest.NewRecorder()
	s.DeleteS3Config()(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DeleteS3Config: expected 200, got %d (%s)", delRec.Code, delRec.Body.String())
	}

	after, found := userinfocache.Get(tok)
	if !found {
		t.Fatal("expected userinfocache entry to still exist after DeleteS3Config")
	}
	vals := after.(Values)
	if vals.Get("S3Enabled") != "false" {
		t.Fatalf("expected cached S3Enabled=false, got %q", vals.Get("S3Enabled"))
	}
	if vals.Get("MediaDelivery") != "base64" {
		t.Fatalf("expected cached MediaDelivery=base64, got %q", vals.Get("MediaDelivery"))
	}
	if vals.Get("S3Bucket") != "" || vals.Get("S3AccessKey") != "" || vals.Get("S3SecretKey") != "" {
		t.Fatalf("expected cached S3 credentials/bucket to be cleared, got bucket=%q key=%q secret=%q",
			vals.Get("S3Bucket"), vals.Get("S3AccessKey"), vals.Get("S3SecretKey"))
	}
}

func TestEditUserS3ConfigUpdatesUserInfoCache(t *testing.T) {
	s := makeTestServer(t)
	tok := "s3-edit-cache-token"
	t.Cleanup(func() {
		userinfocache.Delete(tok)
	})

	createReq := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(`{"name":"S3EditUser","token":"`+tok+`"}`))
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser: got %d (%s)", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode AddUser: %v", err)
	}
	userID := createResp.Data.ID
	t.Cleanup(func() { GetS3Manager().RemoveClient(userID) })

	userinfocache.Set(tok, Values{map[string]string{
		"Id":            userID,
		"Name":          "S3EditUser",
		"Token":         tok,
		"S3Enabled":     "false",
		"MediaDelivery": "base64",
	}}, cache.NoExpiration)

	editPayload := `{"s3Config":{"enabled":true,"endpoint":"https://s3.example.com","region":"us-east-1","bucket":"media-bucket","accessKey":"ak","secretKey":"sk","pathStyle":true,"mediaDelivery":"both","retentionDays":7}}`
	editReq := httptest.NewRequest(http.MethodPut, "/admin/users/"+userID, bytes.NewBufferString(editPayload))
	editReq = mux.SetURLVars(editReq, map[string]string{"id": userID})
	editRec := httptest.NewRecorder()
	s.EditUser()(editRec, editReq)
	if editRec.Code != http.StatusOK {
		t.Fatalf("EditUser(enable S3): expected 200, got %d (%s)", editRec.Code, editRec.Body.String())
	}

	cached, found := userinfocache.Get(tok)
	if !found {
		t.Fatal("expected userinfocache entry after EditUser")
	}
	vals := cached.(Values)
	if vals.Get("S3Enabled") != "true" || vals.Get("MediaDelivery") != "both" || vals.Get("S3Bucket") != "media-bucket" {
		t.Fatalf("expected updated S3 cache fields, got S3Enabled=%q MediaDelivery=%q S3Bucket=%q",
			vals.Get("S3Enabled"), vals.Get("MediaDelivery"), vals.Get("S3Bucket"))
	}

	// Now disable S3 via EditUser and verify cache reflects disabled state.
	disableReq := httptest.NewRequest(http.MethodPut, "/admin/users/"+userID, bytes.NewBufferString(`{"s3Config":{"enabled":false}}`))
	disableReq = mux.SetURLVars(disableReq, map[string]string{"id": userID})
	disableRec := httptest.NewRecorder()
	s.EditUser()(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("EditUser(disable S3): expected 200, got %d (%s)", disableRec.Code, disableRec.Body.String())
	}
	cached2, _ := userinfocache.Get(tok)
	vals2 := cached2.(Values)
	if vals2.Get("S3Enabled") != "false" || vals2.Get("MediaDelivery") != "base64" {
		t.Fatalf("expected disabled S3 cache fields, got S3Enabled=%q MediaDelivery=%q",
			vals2.Get("S3Enabled"), vals2.Get("MediaDelivery"))
	}
}

func TestWmiauS3FallbackQueryUsesDialectSafeBoolean(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		s := &server{db: db}
		if _, err := s.db.Exec(
			"INSERT INTO users (id, name, token, webhook, jid, qrcode, events, proxy_url, s3_enabled, media_delivery) VALUES ($1, 'On', 'tok-on', '', '', '', '', '', true, 's3')",
			"s3-on",
		); err != nil {
			t.Fatalf("insert s3-on: %v", err)
		}
		if _, err := s.db.Exec(
			"INSERT INTO users (id, name, token, webhook, jid, qrcode, events, proxy_url, s3_enabled, media_delivery) VALUES ($1, 'Off', 'tok-off', '', '', '', '', '', false, NULL)",
			"s3-off",
		); err != nil {
			t.Fatalf("insert s3-off: %v", err)
		}

		var cfg struct {
			Enabled       string `db:"s3_enabled"`
			MediaDelivery string `db:"media_delivery"`
		}
		if err := s.db.Get(&cfg, loadUserS3DeliverySQL, "s3-on"); err != nil {
			t.Fatalf("loadUserS3DeliverySQL(s3-on): %v", err)
		}
		if cfg.Enabled != "true" || cfg.MediaDelivery != "s3" {
			t.Fatalf("s3-on got %+v, want true/s3", cfg)
		}
		if err := s.db.Get(&cfg, loadUserS3DeliverySQL, "s3-off"); err != nil {
			t.Fatalf("loadUserS3DeliverySQL(s3-off): %v", err)
		}
		if cfg.Enabled != "false" || cfg.MediaDelivery != "base64" {
			t.Fatalf("s3-off got %+v, want false/base64", cfg)
		}
	})
}

// S3 handlers must serialize with cache fills/invalidation and patch the latest
// entry instead of replacing it with the authenticated request's snapshot.
func TestDeleteS3ConfigRespectsCacheSynchronization(t *testing.T) {
	for _, invalidate := range []bool{false, true} {
		name := "preserve-current-fields"
		if invalidate {
			name = "preserve-invalidation"
		}
		t.Run(name, func(t *testing.T) {
			s := makeTestServer(t)
			s.db.SetMaxOpenConns(1)
			const id, token = "s3-sync-user", "s3-sync-token"
			seedClientHistory(t, s, id, token, 100)
			if _, err := s.db.Exec("UPDATE users SET s3_enabled=true, media_delivery='s3' WHERE id=$1", id); err != nil {
				t.Fatal(err)
			}
			snapshot, found, err := s.cachedUserInfo(context.Background(), token)
			if err != nil || !found {
				t.Fatalf("cache load: found=%t err=%v", found, err)
			}
			t.Cleanup(func() { deleteCachedUserInfo(token); GetS3Manager().RemoveClient(id) })
			req := httptest.NewRequest(http.MethodDelete, "/session/s3/config", nil)
			req = req.WithContext(context.WithValue(req.Context(), "userinfo", snapshot))
			rec := httptest.NewRecorder()
			mu := userInfoCacheLock(token)
			mu.Lock()
			locked := true
			defer func() {
				if locked {
					mu.Unlock()
				}
			}()
			done := make(chan struct{})
			go func() { defer close(done); s.DeleteS3Config()(rec, req) }()
			deadline := time.Now().Add(3 * time.Second)
			for {
				var enabled bool
				if err := s.db.Get(&enabled, "SELECT s3_enabled FROM users WHERE id=$1", id); err != nil {
					t.Fatal(err)
				}
				if !enabled {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("handler did not update database")
				}
				time.Sleep(time.Millisecond)
			}
			select {
			case <-done:
				t.Fatal("S3 handler bypassed cache synchronization")
			case <-time.After(20 * time.Millisecond):
			}
			// Model a mutation already holding the token lock while the handler waits.
			if invalidate {
				userinfocache.Delete(token)
			} else {
				userinfocache.Set(token, Values{m: map[string]string{"Id": id, "Token": token, "Qrcode": "new-qr", "Jid": "111@lid", "Webhook": "https://example.com/new"}}, cache.NoExpiration)
			}
			mu.Unlock()
			locked = false
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("handler did not finish")
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			current, found := userinfocache.Get(token)
			if invalidate {
				if found {
					t.Fatal("S3 handler recreated invalidated entry")
				}
			} else {
				if !found {
					t.Fatal("missing cache entry")
				}
				v := current.(Values)
				if v.Get("Qrcode") != "new-qr" || v.Get("Jid") != "111@lid" || v.Get("Webhook") != "https://example.com/new" || v.Get("S3Enabled") != "false" || v.Get("MediaDelivery") != "base64" {
					t.Fatal("S3 handler lost current fields or failed to clear S3")
				}
			}
			if snapshot.Get("S3Enabled") != "true" {
				t.Fatal("request snapshot mutated")
			}
		})
	}
}
