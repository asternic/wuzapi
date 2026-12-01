package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/patrickmn/go-cache"
)

func TestAuthAliceRejectsEmptyTokenEvenWhenEmptyTokenUserExists(t *testing.T) {
	s := makeTestServer(t)

	if _, err := s.db.Exec(
		"INSERT INTO users (id, name, token, webhook, jid, qrcode, events, proxy_url) VALUES ($1, $2, $3, '', '', '', '', '')",
		"empty-tok-user", "EmptyTok", "",
	); err != nil {
		t.Fatalf("insert empty-token user: %v", err)
	}
	userinfocache.Set("", Values{map[string]string{
		"Id":    "empty-tok-user",
		"Name":  "EmptyTok",
		"Token": "",
	}}, cache.NoExpiration)
	t.Cleanup(func() { userinfocache.Delete("") })

	protected := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, url := range []string{"/session/status", "/session/status?token="} {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s: expected 401 for empty token, got %d (%s)", url, rec.Code, rec.Body.String())
		}
	}
}

func TestAddUserRejectsEmptyToken(t *testing.T) {
	s := makeTestServer(t)

	for _, tok := range []string{"", "   "} {
		body, _ := json.Marshal(map[string]string{
			"name":  "NoTokenUser",
			"token": tok,
		})
		req := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		s.AddUser()(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("AddUser(token=%q): expected 400, got %d (%s)", tok, rec.Code, rec.Body.String())
		}
	}

	var count int
	if err := s.db.Get(&count, "SELECT COUNT(*) FROM users WHERE name = $1", "NoTokenUser"); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 inserted users, got %d", count)
	}
}

func TestEditUserTokenRotationEvictsOldTokenFromCache(t *testing.T) {
	s := makeTestServer(t)
	oldToken := "rotate-old-token"
	newToken := "rotate-new-token"
	t.Cleanup(func() {
		userinfocache.Delete(oldToken)
		userinfocache.Delete(newToken)
	})

	createBody := `{"name":"RotateUser","token":"` + oldToken + `"}`
	createReq := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(createBody))
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser: expected 201, got %d (%s)", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode AddUser response: %v", err)
	}
	userID := createResp.Data.ID

	var authedID, authedToken string
	protected := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := r.Context().Value("userinfo").(Values)
		authedID = info.Get("Id")
		authedToken = info.Get("Token")
		w.WriteHeader(http.StatusOK)
	}))

	// Populate userinfocache with oldToken.
	req := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	req.Header.Set("token", oldToken)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || authedID != userID {
		t.Fatalf("initial auth failed: code=%d id=%q", rec.Code, authedID)
	}

	// Rotate token via EditUser.
	editReq := httptest.NewRequest(http.MethodPut, "/admin/users/"+userID, bytes.NewBufferString(`{"token":"`+newToken+`"}`))
	editReq = mux.SetURLVars(editReq, map[string]string{"id": userID})
	editRec := httptest.NewRecorder()
	s.EditUser()(editRec, editReq)
	if editRec.Code != http.StatusOK {
		t.Fatalf("EditUser: expected 200, got %d (%s)", editRec.Code, editRec.Body.String())
	}

	// Old token must be rejected immediately.
	oldReq := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	oldReq.Header.Set("token", oldToken)
	oldRec := httptest.NewRecorder()
	protected.ServeHTTP(oldRec, oldReq)
	if oldRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected rotated-out token to get 401, got %d (%s)", oldRec.Code, oldRec.Body.String())
	}

	// New token must authenticate as the same user with updated Token value.
	newReq := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	newReq.Header.Set("token", newToken)
	newRec := httptest.NewRecorder()
	protected.ServeHTTP(newRec, newReq)
	if newRec.Code != http.StatusOK {
		t.Fatalf("expected new token to get 200, got %d (%s)", newRec.Code, newRec.Body.String())
	}
	if authedID != userID || authedToken != newToken {
		t.Fatalf("unexpected cached userinfo after rotation: id=%q token=%q", authedID, authedToken)
	}
}

func TestEditUserRejectsDuplicateTokenWithoutCorruptingOtherUserCache(t *testing.T) {
	s := makeTestServer(t)
	tokA := "dup-check-token-a"
	tokB := "dup-check-token-b"
	t.Cleanup(func() {
		userinfocache.Delete(tokA)
		userinfocache.Delete(tokB)
	})

	createUser := func(name, tok string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(`{"name":"`+name+`","token":"`+tok+`"}`))
		rec := httptest.NewRecorder()
		s.AddUser()(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("AddUser(%s): got %d (%s)", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode AddUser: %v", err)
		}
		return resp.Data.ID
	}

	idA := createUser("UserA", tokA)
	idB := createUser("UserB", tokB)

	authAs := func(tok string) (int, string, string) {
		var gotID, gotName string
		protected := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			info := r.Context().Value("userinfo").(Values)
			gotID = info.Get("Id")
			gotName = info.Get("Name")
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/session/status", nil)
		req.Header.Set("token", tok)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		return rec.Code, gotID, gotName
	}

	// Warm caches for both users.
	if code, id, _ := authAs(tokA); code != http.StatusOK || id != idA {
		t.Fatalf("warm cache A failed: code=%d id=%q", code, id)
	}
	if code, id, _ := authAs(tokB); code != http.StatusOK || id != idB {
		t.Fatalf("warm cache B failed: code=%d id=%q", code, id)
	}

	// Attempt to change UserA's token to UserB's token -> must return 409 Conflict.
	editReq := httptest.NewRequest(http.MethodPut, "/admin/users/"+idA, bytes.NewBufferString(`{"name":"HijackA","token":"`+tokB+`"}`))
	editReq = mux.SetURLVars(editReq, map[string]string{"id": idA})
	editRec := httptest.NewRecorder()
	s.EditUser()(editRec, editReq)
	if editRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate token, got %d (%s)", editRec.Code, editRec.Body.String())
	}

	// UserB's cached identity must remain intact.
	if code, id, name := authAs(tokB); code != http.StatusOK || id != idB || name != "UserB" {
		t.Fatalf("UserB cache corrupted: code=%d id=%q name=%q", code, id, name)
	}

	// Re-submitting UserA's own unchanged token must still succeed.
	sameReq := httptest.NewRequest(http.MethodPut, "/admin/users/"+idA, bytes.NewBufferString(`{"name":"UserARenamed","token":"`+tokA+`"}`))
	sameReq = mux.SetURLVars(sameReq, map[string]string{"id": idA})
	sameRec := httptest.NewRecorder()
	s.EditUser()(sameRec, sameReq)
	if sameRec.Code != http.StatusOK {
		t.Fatalf("expected 200 when keeping own token, got %d (%s)", sameRec.Code, sameRec.Body.String())
	}
	if code, id, name := authAs(tokA); code != http.StatusOK || id != idA || name != "UserARenamed" {
		t.Fatalf("UserA update failed: code=%d id=%q name=%q", code, id, name)
	}
}

func TestDeleteUserEvictsTokenFromCache(t *testing.T) {
	s := makeTestServer(t)
	tok := "delete-evict-token"
	t.Cleanup(func() { userinfocache.Delete(tok) })

	createReq := httptest.NewRequest(http.MethodPost, "/admin/users", bytes.NewBufferString(`{"name":"DelUser","token":"`+tok+`"}`))
	createRec := httptest.NewRecorder()
	s.AddUser()(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("AddUser: got %d (%s)", createRec.Code, createRec.Body.String())
	}
	var resp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode AddUser: %v", err)
	}
	userID := resp.Data.ID

	protected := s.authalice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Warm userinfocache.
	req := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	req.Header.Set("token", tok)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial auth failed: got %d", rec.Code)
	}

	// Delete user via DELETE /admin/users/{id}.
	delReq := httptest.NewRequest(http.MethodDelete, "/admin/users/"+userID, nil)
	delReq = mux.SetURLVars(delReq, map[string]string{"id": userID})
	delRec := httptest.NewRecorder()
	s.DeleteUser()(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DeleteUser: expected 200, got %d (%s)", delRec.Code, delRec.Body.String())
	}

	// Deleted user's token must be rejected immediately.
	afterReq := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	afterReq.Header.Set("token", tok)
	afterRec := httptest.NewRecorder()
	protected.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected deleted user's token to get 401, got %d (%s)", afterRec.Code, afterRec.Body.String())
	}
}
