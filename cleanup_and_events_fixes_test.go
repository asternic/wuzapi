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

func TestDeleteUserCleansHistoryAndS3Client(t *testing.T) {
	s := makeTestServer(t)
	const userID, token = "del-user-cleanup", "del-user-cleanup-tok"
	seedClientHistory(t, s, userID, token, 100)
	t.Cleanup(func() { deleteCachedUserInfo(token); GetS3Manager().RemoveClient(userID) })

	if err := s.saveMessageToHistory(userID, "123@s.whatsapp.net", "123@s.whatsapp.net", "m1", "text", "hello", "", "", "{}", time.Now()); err != nil {
		t.Fatalf("saveMessageToHistory: %v", err)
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
	if histCount != 0 {
		t.Fatalf("DeleteUser left %d orphaned message_history rows", histCount)
	}
	if _, _, ok := GetS3Manager().GetClient(userID); ok {
		t.Fatal("DeleteUser left S3 client and credentials in memory")
	}
}

func TestDeleteUserCompleteInitializesLazyS3AndRemovesClientFromMemory(t *testing.T) {
	s := makeTestServer(t)
	const userID, token = "del-full-s3-lazy", "del-full-s3-lazy-tok"
	seedClientHistory(t, s, userID, token, 100)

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

	req := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/admin/users/"+userID+"/full", nil), map[string]string{"id": userID})
	rec := httptest.NewRecorder()
	s.DeleteUserComplete()(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DeleteUserComplete status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if deleteCalls.Load() != 1 {
		t.Fatalf("expected DeleteObjects to be called once on S3 after lazy load, got %d", deleteCalls.Load())
	}
	if _, _, ok := GetS3Manager().GetClient(userID); ok {
		t.Fatal("DeleteUserComplete left S3 client and credentials in memory")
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

	// Invalid phone must return 400 (not an empty 200 OK).
	reqBad := httptest.NewRequest(http.MethodPost, "/user/info", strings.NewReader(`{"Phone":[""]}`))
	reqBad = reqBad.WithContext(context.WithValue(reqBad.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	recBad := httptest.NewRecorder()
	s.GetUser()(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("GetUser(invalid phone) status = %d, want 400 (body=%q)", recBad.Code, recBad.Body.String())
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
