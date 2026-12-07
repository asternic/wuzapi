package main

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

func TestStdioAdminDeleteBlocksPathInjection(t *testing.T) {
	s := makeTestServer(t)

	addResp := executeRequest(t, s, newRequest("1", "admin.users.add", map[string]interface{}{
		"adminToken": "test-admin-token",
		"name":       "Target",
		"token":      "target-token-inj",
	}).toJSON(t))
	if addResp["error"] != nil {
		t.Fatalf("add user failed: %v", addResp["error"])
	}
	userID := addResp["result"].(map[string]interface{})["id"].(string)
	t.Cleanup(func() { userinfocache.Delete("target-token-inj") })

	// Attempt route injection via userId="<id>/full" on admin.users.delete.
	delResp := executeRequest(t, s, newRequest("2", "admin.users.delete", map[string]interface{}{
		"adminToken": "test-admin-token",
		"userId":     userID + "/full",
	}).toJSON(t))

	if delResp["error"] == nil {
		t.Fatalf("expected 400 error for injected userId, got success: %v", delResp)
	}
	errObj := delResp["error"].(map[string]interface{})
	if int(errObj["code"].(float64)) != 400 {
		t.Fatalf("expected error code 400, got %v", errObj)
	}

	// Verify the user was NOT deleted by DeleteUserComplete.
	var count int
	if err := s.db.Get(&count, "SELECT COUNT(*) FROM users WHERE id = $1", userID); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if count != 1 {
		t.Fatalf("user was deleted via path injection! remaining count=%d", count)
	}
}

func TestStdioMalformedPathAndQueryParamsDoNotPanic(t *testing.T) {
	s := makeTestServer(t)

	addResp := executeRequest(t, s, newRequest("1", "admin.users.add", map[string]interface{}{
		"adminToken": "test-admin-token",
		"name":       "SafeUser",
		"token":      "safe-stdio-tok",
	}).toJSON(t))
	if addResp["error"] != nil {
		t.Fatalf("add user failed: %v", addResp["error"])
	}
	t.Cleanup(func() { userinfocache.Delete("safe-stdio-tok") })

	cases := []struct {
		name   string
		method string
		params map[string]interface{}
	}{
		{
			name:   "admin.users.get with space and invalid escape",
			method: "admin.users.get",
			params: map[string]interface{}{"adminToken": "test-admin-token", "userId": "bad %zz id"},
		},
		{
			name:   "user.lid with space and invalid escape",
			method: "user.lid",
			params: map[string]interface{}{"token": "safe-stdio-tok", "jid": "bad %zz@s.whatsapp.net"},
		},
		{
			name:   "user.lid with slash injection",
			method: "user.lid",
			params: map[string]interface{}{"token": "safe-stdio-tok", "jid": "a/b"},
		},
		{
			name:   "chat.history with space and invalid escape",
			method: "chat.history",
			params: map[string]interface{}{"token": "safe-stdio-tok", "chat_jid": "bad %zz@s.whatsapp.net"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("stdio request panicked: %v", r)
				}
			}()
			resp := executeRequest(t, s, newRequest("req", tc.method, tc.params).toJSON(t))
			if resp["jsonrpc"] != "2.0" {
				t.Fatalf("expected valid JSON-RPC 2.0 response without panic, got: %v", resp)
			}
			if tc.name == "user.lid with slash injection" && resp["error"] == nil {
				t.Fatalf("expected error for slash injection in jid, got: %v", resp)
			}
		})
	}
}

func TestStdioChatMessagesEncodesLargeBeforeAsInteger(t *testing.T) {
	s := makeTestServer(t)

	addResp := executeRequest(t, s, newRequest("1", "admin.users.add", map[string]interface{}{
		"adminToken": "test-admin-token",
		"name":       "MsgUser",
		"token":      "msg-before-tok",
		"history":    50,
	}).toJSON(t))
	if addResp["error"] != nil {
		t.Fatalf("add user failed: %v", addResp["error"])
	}
	userID := addResp["result"].(map[string]interface{})["id"].(string)
	t.Cleanup(func() { userinfocache.Delete("msg-before-tok") })

	// Insert two rows with IDs >= 1,000,000 so fmt.Sprint(float64) would emit "1e+06" / "1.7e+09".
	if _, err := s.db.Exec(
		"INSERT INTO message_history (id, user_id, chat_jid, sender_jid, message_id, timestamp, sent_at, message_type, text_content, media_link, quoted_message_id, datajson) VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'text', 'older', '', '', '')",
		1699999999, userID, "5511999999999@s.whatsapp.net", "5511999999999@s.whatsapp.net", "M-OLD",
	); err != nil {
		t.Fatalf("insert older message: %v", err)
	}
	if _, err := s.db.Exec(
		"INSERT INTO message_history (id, user_id, chat_jid, sender_jid, message_id, timestamp, sent_at, message_type, text_content, media_link, quoted_message_id, datajson) VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'text', 'cursor', '', '', '')",
		1700000000, userID, "5511999999999@s.whatsapp.net", "5511999999999@s.whatsapp.net", "M-CUR",
	); err != nil {
		t.Fatalf("insert cursor message: %v", err)
	}

	// 1700000000 formats as "1.7e+09" with fmt.Sprint(float64), which fails integer parsing.
	resp := executeRequest(t, s, newRequest("2", "chat.messages", map[string]interface{}{
		"token":    "msg-before-tok",
		"chat_jid": "5511999999999@s.whatsapp.net",
		"before":   1700000000,
		"limit":    20,
	}).toJSON(t))

	if resp["error"] != nil {
		t.Fatalf("expected chat.messages with before=1700000000 to succeed, got error: %v", resp["error"])
	}
}

func TestStdioGroupInfoAndInviteLinkForwardQueryParams(t *testing.T) {
	s := makeTestServer(t)

	addResp := executeRequest(t, s, newRequest("1", "admin.users.add", map[string]interface{}{
		"adminToken": "test-admin-token",
		"name":       "GroupUser",
		"token":      "group-qp-tok",
	}).toJSON(t))
	if addResp["error"] != nil {
		t.Fatalf("add user failed: %v", addResp["error"])
	}
	userID := addResp["result"].(map[string]interface{})["id"].(string)
	t.Cleanup(func() {
		userinfocache.Delete("group-qp-tok")
		clientManager.DeleteWhatsmeowClient(userID)
	})

	clientManager.SetWhatsmeowClient(userID, &whatsmeow.Client{Store: &store.Device{}})

	// group.info must forward groupJID instead of failing with "missing groupJID parameter".
	infoResp := executeRequest(t, s, newRequest("2", "group.info", map[string]interface{}{
		"token":    "group-qp-tok",
		"groupJID": "@g.us",
	}).toJSON(t))
	errMsg := infoResp["error"].(map[string]interface{})["message"].(string)
	if !strings.Contains(errMsg, "could not parse Group JID") {
		t.Fatalf("expected parse error proving groupJID query param reached handler, got: %q", errMsg)
	}

	// group.invitelink must forward both groupJID and reset query params.
	linkResp := executeRequest(t, s, newRequest("3", "group.invitelink", map[string]interface{}{
		"token":    "group-qp-tok",
		"groupJID": "120363123456789012@g.us",
		"reset":    "notabool",
	}).toJSON(t))
	linkErr := linkResp["error"].(map[string]interface{})["message"].(string)
	if !strings.Contains(linkErr, "invalid reset parameter") {
		t.Fatalf("expected invalid reset parameter error proving both groupJID and reset were forwarded, got: %q", linkErr)
	}
}

func TestStdioSessionDisconnectForwardsClearParam(t *testing.T) {
	s := makeTestServer(t)

	addResp := executeRequest(t, s, newRequest("1", "admin.users.add", map[string]interface{}{
		"adminToken": "test-admin-token",
		"name":       "DiscUser",
		"token":      "disc-clear-tok",
		"events":     "Message",
	}).toJSON(t))
	if addResp["error"] != nil {
		t.Fatalf("add user failed: %v", addResp["error"])
	}
	userID := addResp["result"].(map[string]interface{})["id"].(string)
	killCh := make(chan bool, 1)
	setKillChannel(userID, killCh)
	t.Cleanup(func() {
		userinfocache.Delete("disc-clear-tok")
		deleteKillChannel(userID, killCh)
	})

	resp := executeRequest(t, s, newRequest("2", "session.disconnect", map[string]interface{}{
		"token": "disc-clear-tok",
		"clear": true,
	}).toJSON(t))
	if resp["error"] != nil {
		t.Fatalf("session.disconnect failed: %v", resp["error"])
	}

	var events string
	if err := s.db.Get(&events, "SELECT events FROM users WHERE id = $1", userID); err != nil {
		t.Fatalf("read events: %v", err)
	}
	if events != "" {
		t.Fatalf("expected session.disconnect with clear=true to clear events, still got %q", events)
	}
}
