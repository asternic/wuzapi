package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/gorilla/mux"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestDeleteUserPreservesHistoryAndClearsCaches(t *testing.T) {
	s := makeTestServer(t)
	const userID, token = "del-user-cleanup", "del-user-cleanup-tok"
	seedClientHistory(t, s, userID, token, 100)
	t.Cleanup(func() { deleteCachedUserInfo(token); GetS3Manager().RemoveClient(userID) })

	if err := s.saveMessageToHistory(userID, "123@s.whatsapp.net", "123@s.whatsapp.net", "m1", "text", "hello", "", "", "{}", time.Now()); err != nil {
		t.Fatalf("saveMessageToHistory: %v", err)
	}
	key := historyChatKey{userID: userID, chatJID: "123@s.whatsapp.net"}
	s.historySaves = map[historyChatKey]uint64{key: 1}
	if _, ok, err := s.cachedUserInfo(context.Background(), token); err != nil || !ok {
		t.Fatal("could not populate user cache")
	}
	if err := GetS3Manager().InitializeS3Client(userID, &S3Config{
		Enabled: true, Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk", PathStyle: true,
	}); err != nil {
		t.Fatalf("InitializeS3Client: %v", err)
	}

	req := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/admin/users/"+userID, nil), map[string]string{"id": userID})
	rec := httptest.NewRecorder()
	s.DeleteUser()(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DeleteUser status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	var histCount int
	if err := s.db.Get(&histCount, "SELECT COUNT(*) FROM message_history WHERE user_id = $1", userID); err != nil {
		t.Fatalf("count history: %v", err)
	}
	if histCount != 1 {
		t.Fatalf("simple deletion left %d messages, want 1", histCount)
	}
	if _, ok := s.historySaves[key]; ok {
		t.Fatal("history counter retained")
	}
	if _, ok := userinfocache.Get(token); ok {
		t.Fatal("deleted user still cached")
	}
	if _, _, ok := GetS3Manager().GetClient(userID); ok {
		t.Fatal("DeleteUser left S3 client and credentials in memory")
	}
}

func TestDeleteUserCompleteInitializesLazyS3AndRemovesClientFromMemory(t *testing.T) {
	for _, tc := range []struct {
		name           string
		partial, stdio bool
	}{{"success", false, false}, {"partial", true, false}, {"preserve-stdio", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := makeTestServer(t)
			const userID, token = "del-full-s3-lazy", "del-full-s3-lazy-tok"
			seedClientHistory(t, s, userID, token, 100)

			if err := s.saveMessageToHistory(userID, "123@s.whatsapp.net", "123@s.whatsapp.net", "m1", "text", "hello", "", "", "{}", time.Now()); err != nil {
				t.Fatal(err)
			}
			var deleteCalls atomic.Int32
			fakeS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>test-bucket</Name>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>users/` + userID + `/file.jpg</Key><Size>12</Size></Contents>
</ListBucketResult>`))
					return
				}
				if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
					deleteCalls.Add(1)
					if tc.partial {
						_, _ = w.Write([]byte(`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Error><Key>private-file.jpg</Key><Code>AccessDenied</Code><Message>internal-provider-message</Message></Error></DeleteResult>`))
						return
					}
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Deleted><Key>users/` + userID + `/file.jpg</Key></Deleted>
</DeleteResult>`))
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer fakeS3.Close()

			if _, err := s.db.Exec(
				`UPDATE users SET s3_enabled=true, s3_endpoint=$1, s3_region='us-east-1', s3_bucket='test-bucket', s3_access_key='ak', s3_secret_key='sk', s3_path_style=true WHERE id=$2`,
				fakeS3.URL, userID,
			); err != nil {
				t.Fatalf("configure S3 in DB: %v", err)
			}

			prevDB := GetS3Manager().db
			GetS3Manager().SetDB(s.db)
			GetS3Manager().RemoveClient(userID) // Simulate cold restart with no S3 client in RAM
			t.Cleanup(func() {
				GetS3Manager().RemoveClient(userID)
				GetS3Manager().SetDB(prevDB)
				deleteCachedUserInfo(token)
			})

			var data map[string]any
			if tc.stdio {
				result := executeRequest(t, s, newRequest("del", "admin.users.delete.preserve_devices", map[string]any{"userId": userID, "adminToken": "test-admin-token"}).toJSON(t))
				data = assertJSONRPC20Success(t, result, "del").(map[string]any)
				if data["devices_preserved"] != true {
					t.Fatal("missing device preservation flag")
				}
			} else {
				req := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/admin/users/"+userID+"/full", nil), map[string]string{"id": userID})
				rec := httptest.NewRecorder()
				s.DeleteUserComplete()(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("DeleteUserComplete status = %d, want 200 (%s)", rec.Code, rec.Body.String())
				}
				var body struct {
					Data    map[string]any
					Success bool
					Details string
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.Success {
					t.Fatal("expected success")
				}
				if tc.partial && strings.Contains(body.Details, "completely") {
					t.Error("response claims complete cleanup")
				}
				data = body.Data
			}
			warning, _ := data["warning"].(string)
			if tc.partial != strings.Contains(warning, "S3") || strings.Contains(warning, "private-file") || strings.Contains(warning, "internal-provider") {
				t.Errorf("unexpected cleanup warning %q", warning)
			}
			for _, query := range []string{"SELECT COUNT(*) FROM message_history WHERE user_id=$1", "SELECT COUNT(*) FROM users WHERE id=$1"} {
				var n int
				if err := s.db.Get(&n, query, userID); err != nil || n != 0 {
					t.Errorf("cleanup left rows for %s: %d (%v)", query, n, err)
				}
			}
			if deleteCalls.Load() != 1 {
				t.Fatalf("expected DeleteObjects to be called once on S3 after lazy load, got %d", deleteCalls.Load())
			}
			if _, _, ok := GetS3Manager().GetClient(userID); ok {
				t.Fatal("DeleteUserComplete left S3 client and credentials in memory")
			}
		})
	}
}

func TestDeleteAllUserObjectsReportsPartialBatchErrors(t *testing.T) {
	const userID = "s3-partial-err-user"
	fakeS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>test-bucket</Name>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>users/` + userID + `/locked.bin</Key><Size>4</Size></Contents>
</ListBucketResult>`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Error><Key>users/` + userID + `/locked.bin</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>
</DeleteResult>`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer fakeS3.Close()

	if err := GetS3Manager().InitializeS3Client(userID, &S3Config{
		Enabled: true, Endpoint: fakeS3.URL, Region: "us-east-1", Bucket: "test-bucket", AccessKey: "ak", SecretKey: "sk", PathStyle: true,
	}); err != nil {
		t.Fatalf("InitializeS3Client: %v", err)
	}
	t.Cleanup(func() { GetS3Manager().RemoveClient(userID) })

	err := GetS3Manager().DeleteAllUserObjects(context.Background(), userID)
	if err == nil {
		t.Fatal("DeleteAllUserObjects returned nil despite partial DeleteObjects errors")
	}
	if !strings.Contains(err.Error(), "locked.bin") {
		t.Fatalf("expected error to mention failed key, got %v", err)
	}
}

func TestGetUserParsesBarePhoneAndRejectsInvalidWith400(t *testing.T) {
	const userID = "getuser-parse-test"
	clientManager.SetWhatsmeowClient(userID, whatsmeow.NewClient(&store.Device{}, nil))
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	s := &server{}

	for _, invalid := range []string{"", " ", "+", "abc", "++123", "123@", "@lid", "123@@s.whatsapp.net", "123@invalid", "abc@lid", "123:-1@lid", "123:65536@s.whatsapp.net"} {
		payload, _ := json.Marshal(map[string][]string{"Phone": {"5511999999999", invalid}})
		req := httptest.NewRequest(http.MethodPost, "/user/info", bytes.NewReader(payload))
		req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
		rec := httptest.NewRecorder()
		s.GetUser()(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("Phone %q returned %d, want 400", invalid, rec.Code)
		}
	}
	// Bare phone number must parse via parseJID and proceed to GetUserInfo (which returns 500 websocket not connected).
	reqBare := httptest.NewRequest(http.MethodPost, "/user/info", strings.NewReader(`{"Phone":["5511999999999"]}`))
	reqBare = reqBare.WithContext(context.WithValue(reqBare.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	recBare := httptest.NewRecorder()
	s.GetUser()(recBare, reqBare)
	if recBare.Code != http.StatusInternalServerError || !strings.Contains(recBare.Body.String(), "websocket not connected") {
		t.Fatalf("GetUser(bare phone) status = %d, body = %q; want 500 websocket not connected", recBare.Code, recBare.Body.String())
	}
}

func TestLiveContactAndLocationHistoryPreservesName(t *testing.T) {
	s := makeTestServer(t)
	const userID, token = "contact-loc-history-user", "contact-loc-history-tok"
	seedClientHistory(t, s, userID, token, 50)
	t.Cleanup(func() { deleteCachedUserInfo(token) })

	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id":            userID,
		"Token":         token,
		"Name":          "HistInst",
		"History":       "50",
		"S3Enabled":     "false",
		"MediaDelivery": "base64",
	}})

	chat := types.NewJID("5511988887777", types.DefaultUserServer)
	mycli := &MyClient{WAClient: whatsmeow.NewClient(&store.Device{}, nil), userID: userID, token: token, db: s.db, s: s}

	mycli.myEventHandler(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
			ID:            "msg-contact-1",
			Timestamp:     time.Unix(1700000100, 0),
		},
		Message: &waE2E.Message{
			ContactMessage: &waE2E.ContactMessage{DisplayName: proto.String("Alice Silva")},
		},
	})

	mycli.myEventHandler(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
			ID:            "msg-location-1",
			Timestamp:     time.Unix(1700000200, 0),
		},
		Message: &waE2E.Message{
			LocationMessage: &waE2E.LocationMessage{Name: proto.String("HQ Office")},
		},
	})

	var rows []HistoryMessage
	if err := s.db.Select(&rows, "SELECT * FROM message_history WHERE user_id = $1 ORDER BY message_id", userID); err != nil {
		t.Fatalf("query history: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 history rows, got %d", len(rows))
	}
	byID := map[string]HistoryMessage{}
	for _, r := range rows {
		byID[r.MessageID] = r
	}
	if byID["msg-contact-1"].TextContent != "Alice Silva" {
		t.Fatalf("contact text_content = %q, want %q", byID["msg-contact-1"].TextContent, "Alice Silva")
	}
	if byID["msg-location-1"].TextContent != "HQ Office" {
		t.Fatalf("location text_content = %q, want %q", byID["msg-location-1"].TextContent, "HQ Office")
	}
}

func TestStreamReplacedAndAccountReachoutTimelockEmitWebhooks(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	s := makeTestServer(t)

	if !isValidEventType("AccountReachoutTimelock") {
		t.Fatal("AccountReachoutTimelock is not in supportedEventTypes")
	}

	hits := make(chan string, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&payload); err == nil {
			if typ, _ := payload["type"].(string); typ != "" {
				hits <- typ
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	const userID, token = "events-m11-user", "events-m11-token"
	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id":      userID,
		"Token":   token,
		"Name":    "EventsInst",
		"Events":  "StreamReplaced,AccountReachoutTimelock",
		"Webhook": hookSrv.URL,
	}})
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() {
		userinfocache.Delete(token)
		clientManager.DeleteHTTPClient(userID)
	})

	mycli := &MyClient{userID: userID, token: token, db: s.db, s: s}
	mycli.myEventHandler(&events.StreamReplaced{})
	mycli.myEventHandler(&events.NotifyAccountReachoutTimelock{EnforcementType: "test", IsActive: true})

	got := map[string]bool{}
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case typ := <-hits:
			got[typ] = true
		case <-deadline:
			t.Fatalf("missing expected webhook types; got %v", got)
		}
	}
	if !got["StreamReplaced"] || !got["AccountReachoutTimelock"] {
		t.Fatalf("unexpected webhook types: %v", got)
	}
}

func TestDeleteMissingUserPreservesRelatedRows(t *testing.T) {
	s := makeTestServer(t)
	const id = "missing-user"
	seedClientHistory(t, s, id, "missing-test-token", 50)
	if err := s.saveMessageToHistory(id, "123@s.whatsapp.net", "123@s.whatsapp.net", "m1", "text", "hello", "", "", "{}", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM users WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO disappearing_chats(user_id,account_jid,chat_jid) VALUES ($1,'account','chat')", id); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.DeleteUser()(rec, mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/admin/users/"+id, nil), map[string]string{"id": id}))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", rec.Code)
	}
	for _, table := range []string{"message_history", "disappearing_chats"} {
		var count int
		if err := s.db.Get(&count, "SELECT COUNT(*) FROM "+table+" WHERE user_id=$1", id); err != nil || count != 1 {
			t.Errorf("404 changed %s: count=%d, err=%v", table, count, err)
		}
	}
}

func TestParseUserInfoJIDPreservesExplicitIdentifiers(t *testing.T) {
	for input, want := range map[string]types.JID{
		"  +12345  ":             types.NewJID("12345", types.DefaultUserServer),
		"12345":                  types.NewJID("12345", types.DefaultUserServer),
		"12345@s.whatsapp.net":   types.NewJID("12345", types.DefaultUserServer),
		"12345@lid":              types.NewJID("12345", types.HiddenUserServer),
		"12345.1:7@lid":          {User: "12345", Server: types.HiddenUserServer, RawAgent: 1, Device: 7},
		"12345:7@s.whatsapp.net": {User: "12345", Server: types.DefaultUserServer, Device: 7},
		"12345@hosted.lid":       types.NewJID("12345", types.HostedLIDServer),
	} {
		if got, ok := parseUserInfoJID(input); !ok || got != want {
			t.Errorf("parseUserInfoJID(%q) = %+v, %v, want %+v", input, got, ok, want)
		}
	}
}
