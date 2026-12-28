package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/jmoiron/sqlx"
)

func tokenAuthStatus(s *server, token string, header bool) int {
	req := httptest.NewRequest(http.MethodGet, "/webhook", nil)
	if header {
		req.Header.Set("token", token)
	} else {
		req.URL.RawQuery = url.Values{"token": {token}}.Encode()
	}
	rec := httptest.NewRecorder()
	s.authalice(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)
	return rec.Code
}

func TestInvalidUserTokensRejectedBeforeCacheAndDB(t *testing.T) {
	s := &server{} // A database lookup would panic.
	for _, token := range []string{strings.Repeat("é", maxUserTokenBytes/2) + "x", "bad\x00token", "bad\xfftoken"} {
		for _, warm := range []bool{false, true} {
			if warm {
				userinfocache.Set(token, Values{m: map[string]string{"Id": "invalid-fixture"}}, -1)
				t.Cleanup(func() { deleteCachedUserInfo(token) })
			}
			for _, header := range []bool{false, true} {
				if got := tokenAuthStatus(s, token, header); got != 401 {
					t.Fatalf("warm=%v header=%v: got %d", warm, header, got)
				}
			}
		}
	}
}

func tokenAdminStatus(t *testing.T, s *server, id, token string) int {
	t.Helper()
	body, err := json.Marshal(map[string]string{"name": "Changed", "token": token})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if id == "" {
		s.AddUser()(rec, httptest.NewRequest("POST", "/admin/users", strings.NewReader(string(body))))
	} else {
		req := httptest.NewRequest("PUT", "/admin/users/"+id, strings.NewReader(string(body)))
		s.EditUser()(rec, mux.SetURLVars(req, map[string]string{"id": id}))
	}
	return rec.Code
}

func TestTokenCollationUpgrade(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := createMigrationsTable(db); err != nil {
			t.Fatal(err)
		}
		for _, m := range migrations {
			if m.ID < 20 {
				if err := applyMigration(db, m); err != nil {
					t.Fatal(err)
				}
			}
		}
		long := "Legacy" + strings.Repeat("a", maxUserTokenBytes)
		boundary := strings.Repeat("é", maxUserTokenBytes/2)
		tokens := map[string]string{"legacy": long, "upper": "Case-é", "lower": "case-é"}
		if db.DriverName() == "sqlite" {
			tokens["nul"] = "old\x00value"
		}
		for id, token := range tokens {
			if _, err := db.Exec("INSERT INTO users(id,name,token) VALUES($1,'Original',$2)", id, token); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { deleteCachedUserInfo(token) })
		}
		for range 2 {
			if err := initializeSchema(db); err != nil {
				t.Fatal(err)
			}
		}
		if db.DriverName() == "postgres" {
			var ok bool
			if err := db.Get(&ok, `SELECT a.attcollation = 'pg_catalog."C"'::regcollation AND i.indcollation[0] = a.attcollation AND i.indisunique AND i.indisvalid
			FROM pg_attribute a JOIN pg_index i ON i.indrelid=a.attrelid
			WHERE a.attrelid='users'::regclass AND a.attname='token' AND i.indexrelid='idx_users_token'::regclass`); err != nil || !ok {
				t.Fatalf("column/index collation or uniqueness: ok=%v err=%v", ok, err)
			}
		}
		s := &server{db: db}
		if err := s.loadLegacyTokens(); err != nil {
			t.Fatal(err)
		}
		for id, token := range tokens {
			for _, header := range []bool{true, false} {
				if tokenAuthStatus(s, token, header) != 200 {
					t.Fatalf("legacy auth failed for %s", id)
				}
			}
			if info, found, err := s.cachedUserInfo(t.Context(), token); err != nil || !found || info.Get("Id") != id {
				t.Fatalf("wrong owner for %s", id)
			}
		}
		if s.acceptsUserToken(strings.ToUpper(long)) || tokenAuthStatus(s, "CASE-é", true) != 401 {
			t.Fatal("inexact token accepted")
		}
		for _, invalid := range []string{boundary + "x", "new\x00token"} {
			if tokenAdminStatus(t, s, "", invalid) != 400 || tokenAdminStatus(t, s, "upper", invalid) != 400 {
				t.Fatal("invalid create/edit accepted")
			}
		}
		var name string
		if err := db.Get(&name, "SELECT name FROM users WHERE id='upper'"); err != nil || name != "Original" {
			t.Fatal("rejected edit changed name")
		}
		if tokenAdminStatus(t, s, "", boundary) != 201 || tokenAdminStatus(t, s, "", boundary) != 409 {
			t.Fatal("byte boundary or uniqueness failed")
		}
		if tokenAdminStatus(t, s, "legacy", long) != 200 || tokenAdminStatus(t, s, "legacy", "replacement-fixture") != 200 {
			t.Fatal("legacy edit or rotation failed")
		}
		t.Cleanup(func() { deleteCachedUserInfo("replacement-fixture") })
		if tokenAuthStatus(s, long, true) != 401 || tokenAuthStatus(s, "replacement-fixture", true) != 200 {
			t.Fatal("legacy rotation failed")
		}
	})
}

func TestStdioOversizedToken(t *testing.T) {
	s := makeTestServer(t)
	req := newRequest("1", "session.status", map[string]interface{}{"token": strings.Repeat("x", maxUserTokenBytes+1)}).toJSON(t)
	resp := executeRequest(t, s, req)
	if err, ok := resp["error"].(map[string]interface{}); !ok || err["code"] != float64(401) {
		t.Fatal("expected unauthorized stdio error")
	}
}
