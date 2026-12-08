package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/jmoiron/sqlx"
)

func TestAuthRejectsBlankLegacyTokens(t *testing.T) {
	s := makeTestServer(t)
	for i, token := range []string{"", "   ", "\t", "\u00a0\u2003"} {
		id := fmt.Sprintf("blank-token-%d", i)
		if _, err := s.db.Exec("INSERT INTO users(id,name,token) VALUES($1,$2,$3)", id, id, token); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { deleteCachedUserInfo(token) })
		for _, warm := range []bool{false, true} {
			if warm {
				if _, found, err := s.cachedUserInfo(t.Context(), token); err != nil || !found {
					t.Fatalf("legacy fixture load: found=%t err=%v", found, err)
				}
			}
			for _, header := range []bool{false, true} {
				req := httptest.NewRequest(http.MethodGet, "/webhook?"+url.Values{"token": {token}}.Encode(), nil)
				if header {
					req.Header.Set("token", token)
				}
				rec := httptest.NewRecorder()
				s.authalice(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("blank credential reached protected handler") })).ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("blank token case=%d warm=%t header=%t status=%d", i, warm, header, rec.Code)
				}
			}
		}
	}
}

func TestAuthPreservesNonblankLegacyToken(t *testing.T) {
	s := makeTestServer(t)
	const token = " padded-legacy-credential "
	t.Cleanup(func() { deleteCachedUserInfo(token); deleteCachedUserInfo(strings.TrimSpace(token)) })
	if _, err := s.db.Exec("INSERT INTO users(id,name,token) VALUES('padded-legacy','Legacy',$1)", token); err != nil {
		t.Fatal(err)
	}
	handler := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	for _, tc := range []struct {
		token string
		want  int
	}{{token, http.StatusOK}, {strings.TrimSpace(token), http.StatusUnauthorized}} {
		req := httptest.NewRequest(http.MethodGet, "/webhook?"+url.Values{"token": {tc.token}}.Encode(), nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("expected %d, got %d", tc.want, rec.Code)
		}
	}
}

func TestUserTokenConcurrentWrites(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		if db.DriverName() == "sqlite" {
			db.SetMaxOpenConns(1)
		}
		s := &server{db: db}
		for _, mode := range []string{"create", "edit", "mixed"} {
			t.Run(mode, func(t *testing.T) {
				const workers = 16
				target := "concurrent-" + mode + "-token"
				t.Cleanup(func() { deleteCachedUserInfo(target) })
				for i := 0; i < workers; i++ {
					if mode == "create" || (mode == "mixed" && i%2 == 0) {
						continue
					}
					id := fmt.Sprintf("%s-%d", mode, i)
					if _, err := db.Exec("INSERT INTO users(id,name,token) VALUES($1,$2,$3)", id, "Original", id+"-old"); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { deleteCachedUserInfo(id + "-old") })
				}
				type result struct {
					code, want int
					body       string
				}
				start, results := make(chan struct{}), make(chan result, workers)
				for i := 0; i < workers; i++ {
					go func(i int) {
						<-start
						create := mode == "create" || (mode == "mixed" && i%2 == 0)
						method, path, want := http.MethodPost, "/admin/users", http.StatusCreated
						if !create {
							method, path, want = http.MethodPut, fmt.Sprintf("/admin/users/%s-%d", mode, i), http.StatusOK
						}
						req := httptest.NewRequest(method, path, strings.NewReader(`{"name":"Changed","token":"`+target+`"}`))
						rec := httptest.NewRecorder()
						if create {
							s.AddUser()(rec, req)
						} else {
							req = mux.SetURLVars(req, map[string]string{"id": fmt.Sprintf("%s-%d", mode, i)})
							s.EditUser()(rec, req)
						}
						results <- result{rec.Code, want, rec.Body.String()}
					}(i)
				}
				close(start)
				successes := 0
				for i := 0; i < workers; i++ {
					r := <-results
					if r.code == r.want {
						successes++
					} else if r.code != http.StatusConflict {
						t.Errorf("unexpected status %d: %s", r.code, r.body)
					} else if strings.Contains(r.body, target) {
						t.Error("conflict response exposed credential")
					}
				}
				var count int
				if err := db.Get(&count, "SELECT COUNT(*) FROM users WHERE token=$1", target); err != nil {
					t.Fatal(err)
				}
				if successes != 1 || count != 1 {
					t.Fatalf("token assigned more than once: successful requests=%d rows=%d", successes, count)
				}
				// A rejected token edit must not apply the accompanying name change.
				if mode != "create" {
					if err := db.Get(&count, "SELECT COUNT(*) FROM users WHERE id LIKE $1 AND token<>$2 AND name<>$3", mode+"-%", target, "Original"); err != nil {
						t.Fatal(err)
					}
					if count != 0 {
						t.Fatal("rejected edit changed another field")
					}
				}
			})
		}
	})
}

func TestUniqueUserTokenMigration(t *testing.T) {
	for _, token := range []string{"duplicate-credential-fixture", ""} {
		name := "nonblank-duplicates"
		if token == "" {
			name = "empty-duplicates"
		}
		t.Run(name, func(t *testing.T) {
			historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
				if err := createMigrationsTable(db); err != nil {
					t.Fatal(err)
				}
				for _, migration := range migrations {
					if migration.ID != 18 {
						if err := applyMigration(db, migration); err != nil {
							t.Fatal(err)
						}
					}
				}
				for _, id := range []string{"duplicate-a", "duplicate-b"} {
					if _, err := db.Exec("INSERT INTO users(id,name,token) VALUES($1,$1,$2)", id, token); err != nil {
						t.Fatal(err)
					}
				}
				err := initializeSchema(db)
				if err == nil || !strings.Contains(err.Error(), "duplicate-a") || !strings.Contains(err.Error(), "duplicate-b") {
					t.Fatalf("expected actionable duplicate error, got %v", err)
				}
				if token != "" && strings.Contains(err.Error(), token) {
					t.Fatal("migration exposed credential")
				}
				var count int
				if err := db.Get(&count, "SELECT COUNT(*) FROM migrations WHERE id=18"); err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Fatal("failed migration recorded as applied")
				}
				if err := db.Get(&count, "SELECT COUNT(*) FROM users WHERE token=$1", token); err != nil {
					t.Fatal(err)
				}
				if count != 2 {
					t.Fatal("migration changed existing credentials")
				}
				// Once the operator has assigned distinct credentials, migration can retry.
				if _, err := db.Exec("UPDATE users SET token='reassigned-fixture' WHERE id='duplicate-b'"); err != nil {
					t.Fatal(err)
				}
				if err := initializeSchema(db); err != nil {
					t.Fatal(err)
				}
				if err := initializeSchema(db); err != nil {
					t.Fatalf("migration is not idempotent: %v", err)
				}
				_, err = db.Exec("INSERT INTO users(id,name,token) VALUES('new-duplicate','New',$1)", token)
				if !isUserTokenConflict(err) {
					t.Fatalf("unique token index did not reject duplicate: %v", err)
				}
				_, err = db.Exec("UPDATE users SET token=$1 WHERE id='duplicate-b'", token)
				if !isUserTokenConflict(err) {
					t.Fatalf("unique token index did not reject edit: %v", err)
				}
				_, err = db.Exec("INSERT INTO users(id,name,token) VALUES('duplicate-a','New','different-fixture')")
				if err == nil || isUserTokenConflict(err) {
					t.Fatal("unrelated primary-key violation classified as token conflict")
				}
			})
		})
	}
}
