package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jmoiron/sqlx"
)

func TestAddUserDefaultsMediaDeliveryToBase64(t *testing.T) {
	s := makeTestServer(t)

	for _, tc := range []struct {
		name  string
		token string
		body  string
	}{
		{
			name:  "omitted-s3-config",
			token: "tok-adduser-default-media-1",
			body:  `{"name":"NoS3User","token":"tok-adduser-default-media-1"}`,
		},
		{
			name:  "empty-media-delivery",
			token: "tok-adduser-default-media-2",
			body:  `{"name":"EmptyDeliveryUser","token":"tok-adduser-default-media-2","s3Config":{"enabled":false}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { deleteCachedUserInfo(tc.token) })

			req := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(tc.body))
			rec := httptest.NewRecorder()
			s.AddUser()(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("AddUser status = %d, want 201 (%s)", rec.Code, rec.Body.String())
			}

			var resp struct {
				Data struct {
					ID       string `json:"id"`
					S3Config struct {
						MediaDelivery string `json:"media_delivery"`
						RetentionDays int    `json:"retention_days"`
					} `json:"s3_config"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if resp.Data.S3Config.MediaDelivery != "base64" {
				t.Fatalf("response media_delivery = %q, want %q", resp.Data.S3Config.MediaDelivery, "base64")
			}

			var dbDelivery string
			if err := s.db.Get(&dbDelivery, "SELECT media_delivery FROM users WHERE id = $1", resp.Data.ID); err != nil {
				t.Fatalf("query media_delivery: %v", err)
			}
			if dbDelivery != "base64" {
				t.Fatalf("db media_delivery = %q, want %q", dbDelivery, "base64")
			}

			info, found, err := s.cachedUserInfo(context.Background(), tc.token)
			if err != nil || !found {
				t.Fatalf("cachedUserInfo: found=%v err=%v", found, err)
			}
			if info.Get("MediaDelivery") != "base64" {
				t.Fatalf("cached MediaDelivery = %q, want %q", info.Get("MediaDelivery"), "base64")
			}
		})
	}
}

func TestAttachDownloadedMediaTreatsEmptyDeliveryAsBase64(t *testing.T) {
	store, err := newMediaStore(t.TempDir(), 1)
	if err != nil {
		t.Fatalf("newMediaStore: %v", err)
	}
	defer store.shutdown(context.Background())

	f, w, err := store.create("msg-empty-delivery.txt", "text/plain")
	if err != nil {
		t.Fatalf("store.create: %v", err)
	}
	if _, err := w.Write([]byte("hello world")); err != nil {
		w.Close()
		f.Close()
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		f.Close()
		t.Fatalf("close writer: %v", err)
	}
	if err := f.refresh(); err != nil {
		f.Close()
		t.Fatalf("refresh: %v", err)
	}
	defer f.Close()

	mycli := &MyClient{userID: "user-empty-delivery"}
	postmap := make(map[string]interface{})
	owned := mycli.attachDownloadedMedia(
		context.Background(),
		f,
		"text/plain",
		"12345@s.whatsapp.net",
		"msg-1",
		true,
		mediaS3Config{Enabled: "false", MediaDelivery: ""},
		postmap,
	)
	if !owned {
		t.Fatalf("attachDownloadedMedia with empty MediaDelivery returned owned=false, want true")
	}
	if postmap["base64"] != f {
		t.Fatalf("expected postmap[base64] to be populated, got %#v", postmap["base64"])
	}
}

func TestNullableUserAndS3ColumnsSQLiteAndPostgres(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatalf("initializeSchema: %v", err)
		}
		s := &server{db: db}
		const userID = "null-s3-user"
		const token = "null-s3-token"
		t.Cleanup(func() { deleteCachedUserInfo(token); GetS3Manager().RemoveClient(userID) })

		_, err := db.Exec(db.Rebind(`INSERT INTO users (
			id, name, token, webhook, jid, qrcode, events, proxy_url,
			s3_enabled, s3_endpoint, s3_region, s3_bucket, s3_access_key,
			s3_secret_key, s3_path_style, s3_public_url, media_delivery, s3_retention_days
		) VALUES (?, 'NullUser', ?, '', '', '', '', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, '', NULL)`), userID, token)
		if err != nil {
			t.Fatalf("insert user with NULLs: %v", err)
		}

		info, found, err := s.cachedUserInfo(context.Background(), token)
		if err != nil || !found {
			t.Fatalf("cachedUserInfo on NULL columns: found=%v err=%v", found, err)
		}
		if info.Get("MediaDelivery") != "base64" {
			t.Fatalf("cachedUserInfo MediaDelivery = %q, want %q", info.Get("MediaDelivery"), "base64")
		}
		if info.Get("Proxy") != "" {
			t.Fatalf("cachedUserInfo Proxy = %q, want empty", info.Get("Proxy"))
		}

		var s3Delivery struct {
			Enabled       string `db:"s3_enabled"`
			MediaDelivery string `db:"media_delivery"`
		}
		if err := db.Get(&s3Delivery, db.Rebind(loadUserS3DeliverySQL), userID); err != nil {
			t.Fatalf("loadUserS3DeliverySQL: %v", err)
		}
		if s3Delivery.Enabled != "false" || s3Delivery.MediaDelivery != "base64" {
			t.Fatalf("loadUserS3DeliverySQL got %+v, want false/base64", s3Delivery)
		}

		// GetS3Config must not fail with 500 on NULL columns.
		req := httptest.NewRequest(http.MethodGet, "/session/s3/config", nil)
		req = req.WithContext(context.WithValue(req.Context(), "userinfo", info))
		rec := httptest.NewRecorder()
		s.GetS3Config()(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GetS3Config status = %d, want 200 (%s)", rec.Code, rec.Body.String())
		}

		// TestS3Connection must return 400 (S3 not enabled), not 500 scan error.
		req2 := httptest.NewRequest(http.MethodPost, "/session/s3/test", nil)
		req2 = req2.WithContext(context.WithValue(req2.Context(), "userinfo", info))
		rec2 := httptest.NewRecorder()
		s.TestS3Connection()(rec2, req2)
		if rec2.Code != http.StatusBadRequest {
			t.Fatalf("TestS3Connection status = %d, want 400 (%s)", rec2.Code, rec2.Body.String())
		}

		// EnsureClientFromDB must tolerate NULLs cleanly (and initialize when enabled).
		prevDB := GetS3Manager().db
		GetS3Manager().SetDB(db)
		t.Cleanup(func() { GetS3Manager().SetDB(prevDB) })
		if GetS3Manager().EnsureClientFromDB(userID) {
			t.Fatalf("EnsureClientFromDB expected false for disabled/NULL S3")
		}
		if _, err := ProcessOutgoingMedia(userID, "123@s.whatsapp.net", "msg-out-1", []byte("hi"), "text/plain", "a.txt", db); err != nil {
			t.Fatalf("ProcessOutgoingMedia with NULL S3 columns: %v", err)
		}
		if _, err := db.Exec(db.Rebind("UPDATE users SET s3_enabled = true, s3_bucket = 'bkt', s3_region = 'us-east-1', s3_access_key = 'ak', s3_secret_key = 'sk' WHERE id = ?"), userID); err != nil {
			t.Fatalf("enable s3 with remaining NULL cols: %v", err)
		}
		if !GetS3Manager().EnsureClientFromDB(userID) {
			t.Fatalf("EnsureClientFromDB failed when optional S3 columns (endpoint/public_url/path_style) are NULL")
		}
	})
}

type deliverySettings struct {
	PathStyle     bool   `json:"path_style" db:"s3_path_style"`
	MediaDelivery string `json:"media_delivery" db:"media_delivery"`
	RetentionDays int    `json:"retention_days" db:"s3_retention_days"`
}

func TestAddUserS3DefaultsPreserveExplicitValues(t *testing.T) {
	s := makeTestServer(t)
	defaults := deliverySettings{PathStyle: true, MediaDelivery: "base64", RetentionDays: 30}
	for _, tc := range []struct {
		name, config string
		want         deliverySettings
	}{
		{"empty", `{}`, defaults},
		{"null", `null`, defaults},
		{"partial", `{"mediaDelivery":"both"}`, deliverySettings{PathStyle: true, MediaDelivery: "both", RetentionDays: 30}},
		{"explicit", `{"pathStyle":false,"retentionDays":0,"mediaDelivery":"s3"}`, deliverySettings{PathStyle: false, MediaDelivery: "s3", RetentionDays: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := "test-s3-settings-" + tc.name
			t.Cleanup(func() { deleteCachedUserInfo(token) })
			body := `{"name":"fixture","token":"` + token + `","s3Config":` + tc.config + `}`
			rec := httptest.NewRecorder()
			s.AddUser()(rec, httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(body)))
			if rec.Code != http.StatusCreated {
				t.Fatalf("AddUser returned %d", rec.Code)
			}
			var resp struct {
				Data struct {
					Config deliverySettings `json:"s3_config"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Data.Config != tc.want {
				t.Errorf("response: got %+v, want %+v", resp.Data.Config, tc.want)
			}
			var saved deliverySettings
			if err := s.db.Get(&saved, "SELECT s3_path_style,media_delivery,s3_retention_days FROM users WHERE token=$1", token); err != nil {
				t.Fatal(err)
			}
			if saved != tc.want {
				t.Errorf("database: got %+v, want %+v", saved, tc.want)
			}
		})
	}
}

func TestS3SettingsConsistentAcrossEndpoints(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		s := &server{db: db}
		const token = "test-s3-endpoints"
		t.Cleanup(func() { deleteCachedUserInfo(token) })
		db.MustExec(db.Rebind("INSERT INTO users(id,name,token) VALUES ('fixture','fixture',?)"), token)
		info, found, err := s.cachedUserInfo(context.Background(), token)
		if err != nil || !found {
			t.Fatalf("user lookup: found=%v err=%v", found, err)
		}
		defaults := deliverySettings{PathStyle: true, MediaDelivery: "base64", RetentionDays: 30}
		for _, tc := range []struct {
			name                      string
			delivery, pathStyle, days any
			want                      deliverySettings
		}{
			{"empty", "", nil, nil, defaults},
			{"null", nil, nil, nil, defaults},
			{"explicit", "both", false, 0, deliverySettings{MediaDelivery: "both"}},
		} {
			db.MustExec(db.Rebind("UPDATE users SET media_delivery=?,s3_path_style=?,s3_retention_days=? WHERE id='fixture'"), tc.delivery, tc.pathStyle, tc.days)
			for path, handler := range map[string]http.HandlerFunc{"/session/status": s.GetStatus(), "/session/s3/config": s.GetS3Config(), "/admin/users": s.ListUsers()} {
				t.Run(tc.name+path, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, path, nil)
					rec := httptest.NewRecorder()
					handler(rec, req.WithContext(context.WithValue(req.Context(), "userinfo", info)))
					if rec.Code != http.StatusOK {
						t.Fatalf("status %d", rec.Code)
					}
					var resp struct {
						Data json.RawMessage `json:"data"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
						t.Fatal(err)
					}
					var got deliverySettings
					type user struct {
						Config deliverySettings `json:"s3_config"`
					}
					switch path {
					case "/session/s3/config":
						if err := json.Unmarshal(resp.Data, &got); err != nil {
							t.Fatal(err)
						}
					case "/session/status":
						var u user
						if err := json.Unmarshal(resp.Data, &u); err != nil {
							t.Fatal(err)
						}
						got = u.Config
					case "/admin/users":
						var users []user
						if err := json.Unmarshal(resp.Data, &users); err != nil || len(users) != 1 {
							t.Fatalf("users=%d err=%v", len(users), err)
						}
						got = users[0].Config
					}
					if got != tc.want {
						t.Errorf("got %+v, want %+v", got, tc.want)
					}
				})
			}
		}
	})
}
