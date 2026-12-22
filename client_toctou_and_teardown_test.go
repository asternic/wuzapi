package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/jmoiron/sqlx"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/keys"
	"google.golang.org/protobuf/proto"
)

type onReadHookReader struct {
	once sync.Once
	hook func()
	r    io.Reader
}

func (o *onReadHookReader) Read(p []byte) (int, error) {
	o.once.Do(func() {
		if o.hook != nil {
			o.hook()
		}
	})
	return o.r.Read(p)
}

func TestPairPhoneDoesNotPanicWhenClientDeletedDuringBodyRead(t *testing.T) {
	const userID = "toctou-pairphone-user"
	client := whatsmeow.NewClient(&store.Device{NoiseKey: keys.NewKeyPair()}, nil)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	body := &onReadHookReader{
		hook: func() { clientManager.DeleteWhatsmeowClient(userID) },
		r:    strings.NewReader(`{"Phone":"5511999999999"}`),
	}
	req := httptest.NewRequest(http.MethodPost, "/session/pairphone", body)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	rec := httptest.NewRecorder()

	(&server{}).PairPhone()(rec, req)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "client is nil") {
		t.Fatalf("PairPhone status = %d, want 400 without nil client, body=%s", rec.Code, rec.Body.String())
	}
}

func TestSetGroupPhotoDoesNotPanicWhenClientDeletedDuringBodyRead(t *testing.T) {
	const userID = "toctou-groupphoto-user"
	owner := types.NewJID("5511900000001", types.DefaultUserServer)
	client := whatsmeow.NewClient(&store.Device{ID: &owner}, nil)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	// Minimal valid JPEG header bytes.
	jpegBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	payload := `{"GroupJID":"120363000000@g.us","Image":"data:image/jpeg;base64,` + base64.StdEncoding.EncodeToString(jpegBytes) + `"}`
	body := &onReadHookReader{
		hook: func() { clientManager.DeleteWhatsmeowClient(userID) },
		r:    strings.NewReader(payload),
	}
	req := httptest.NewRequest(http.MethodPost, "/group/photo", body)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	rec := httptest.NewRecorder()

	(&server{}).SetGroupPhoto()(rec, req)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "client is nil") {
		t.Fatalf("SetGroupPhoto status = %d, want 500 without nil client, body=%s", rec.Code, rec.Body.String())
	}
}

func TestSendImageDoesNotPanicWhenClientDeletedDuringBodyRead(t *testing.T) {
	const userID = "toctou-sendimage-user"
	owner := types.NewJID("5511900000001", types.DefaultUserServer)
	client := whatsmeow.NewClient(&store.Device{ID: &owner}, nil)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	// 1x1 PNG encoded as data URL.
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	payload := `{"Phone":"120363000000@newsletter","Image":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(pngBytes) + `"}`

	body := &onReadHookReader{
		hook: func() { clientManager.DeleteWhatsmeowClient(userID) },
		r:    bytes.NewBufferString(payload),
	}
	req := httptest.NewRequest(http.MethodPost, "/chat/send/image", body)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	rec := httptest.NewRecorder()

	(&server{}).SendImage()(rec, req)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "client is nil") {
		t.Fatalf("SendImage status = %d, want 500 without nil client, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHistorySyncSnapshotsStoreSynchronouslyAndSurvivesDeviceDelete(t *testing.T) {
	s := makeTestServer(t)
	s.db.SetMaxOpenConns(1)
	const userID, token = "hs-snapshot-user", "hs-snapshot-token"
	seedClientHistory(t, s, userID, token, 50)
	t.Cleanup(func() { deleteCachedUserInfo(token) })

	owner := types.NewADJID("5511900000001", 0, 5)
	// Contacts is deliberately nil to verify no nil-pointer deref inside HistorySync goroutine.
	device := &store.Device{ID: &owner, Contacts: nil}
	waClient := whatsmeow.NewClient(device, nil)
	mycli := &MyClient{WAClient: waClient, userID: userID, token: token, db: s.db, s: s}
	mycli.initHistorySource(device)

	mycli.myEventHandler(historySnapshotEvent())
	// Simulate teardown immediately after dispatch.
	device.ID = nil
	checkHistorySnapshot(t, s, userID, owner)
}

func historySnapshotEvent() *events.HistorySync {
	chatID := "5511988887777@s.whatsapp.net"
	ts := uint64(1700000100)
	return &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(chatID),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									RemoteJID: proto.String(chatID),
									FromMe:    proto.Bool(true),
									ID:        proto.String("hs-out-1"),
								},
								MessageTimestamp: proto.Uint64(ts),
								Message:          &waE2E.Message{Conversation: proto.String("from owner")},
							},
						},
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									RemoteJID: proto.String(chatID),
									FromMe:    proto.Bool(false),
									ID:        proto.String("hs-in-1"),
								},
								MessageTimestamp: proto.Uint64(ts + 1),
								Message:          &waE2E.Message{Conversation: proto.String("from peer")},
							},
						},
					},
				},
			},
		},
	}
}

func checkHistorySnapshot(t *testing.T, s *server, userID string, owner types.JID) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var rows []HistoryMessage
		if err := s.db.Select(&rows, "SELECT * FROM message_history WHERE user_id = $1 ORDER BY message_id", userID); err == nil && len(rows) == 2 {
			byID := map[string]HistoryMessage{}
			for _, r := range rows {
				byID[r.MessageID] = r
			}
			if byID["hs-out-1"].SenderJID != owner.ToNonAD().String() {
				t.Fatalf("hs-out-1 sender = %q, want %q", byID["hs-out-1"].SenderJID, owner.ToNonAD().String())
			}
			if byID["hs-in-1"].TextContent != "from peer" {
				t.Fatalf("hs-in-1 text = %q, want %q", byID["hs-in-1"].TextContent, "from peer")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for HistorySync rows to be persisted")
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestGlobalAndMediaWebhooksDeliverAfterClientTeardown(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	s := makeTestServer(t)

	globalHits := make(chan string, 4)
	globalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		globalHits <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer globalSrv.Close()

	userHits := make(chan string, 4)
	userSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		userHits <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer userSrv.Close()

	prevGlobal := *globalWebhook
	*globalWebhook = globalSrv.URL
	t.Cleanup(func() { *globalWebhook = prevGlobal })

	const userID, token = "teardown-webhook-user", "teardown-webhook-token"
	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id":      userID,
		"Token":   token,
		"Name":    "TeardownInst",
		"Events":  "All",
		"Webhook": userSrv.URL,
	}})
	t.Cleanup(func() {
		userinfocache.Delete(token)
		clientManager.DeleteHTTPClient(userID)
	})

	mycli := &MyClient{userID: userID, token: token, db: s.db, s: s}

	// 1. Regular terminal event: delete HTTP client immediately after sendEventWithWebHook returns.
	clientManager.SetHTTPClient(userID, resty.New())
	sendEventWithWebHook(mycli, map[string]interface{}{"type": "LoggedOut", "event": "bye"}, "")
	clientManager.DeleteHTTPClient(userID)

	select {
	case body := <-globalHits:
		if !strings.Contains(body, "LoggedOut") {
			t.Fatalf("unexpected global webhook body: %s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("global webhook dropped after immediate HTTP client teardown")
	}

	// 2. Media event: delete HTTP client immediately after sendEventWithWebHook returns.
	store, err := newMediaStore(t.TempDir(), 1)
	if err != nil {
		t.Fatalf("newMediaStore: %v", err)
	}
	defer store.shutdown(context.Background())

	f, w, err := store.create("teardown.txt", "text/plain")
	if err != nil {
		t.Fatalf("store.create: %v", err)
	}
	defer f.Close()
	_, _ = w.Write([]byte("media payload"))
	_ = w.Close()
	_ = f.refresh()

	clientManager.SetHTTPClient(userID, resty.New())
	sendEventWithWebHook(mycli, map[string]interface{}{
		"type":   "Message",
		"base64": f,
	}, "")
	clientManager.DeleteHTTPClient(userID)

	// Drain the earlier LoggedOut user webhook hit first if queued, then expect the media payload.
	gotMedia := false
	deadline := time.After(2 * time.Second)
	for !gotMedia {
		select {
		case body := <-userHits:
			if strings.Contains(body, "bWVkaWEgcGF5bG9hZA==") {
				gotMedia = true
			}
		case <-deadline:
			t.Fatal("media webhook dropped after immediate HTTP client teardown")
		}
	}
}

// Signal after the SQL delete, just before Device.Delete clears ID and
// replaces Contacts. Those writes must not race with HistorySync dispatch.
type historyDeleteBarrier struct {
	store.DeviceContainer
	deleted chan struct{}
}

func (b historyDeleteBarrier) DeleteDevice(ctx context.Context, d *store.Device) error {
	err := b.DeviceContainer.DeleteDevice(ctx, d)
	close(b.deleted)
	return err
}

type historyTestContacts struct{ store.ContactStore }

func (historyTestContacts) GetContact(context.Context, types.JID) (types.ContactInfo, error) {
	return types.ContactInfo{PushName: "SnapshotPeer"}, nil
}

func TestHistorySyncConcurrentDeviceDelete(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		s := deviceTestServer(t, db)
		const userID, token = "history-delete", "test-history-delete"
		seedClientHistory(t, s, userID, token, 50)
		t.Cleanup(func() { deleteCachedUserInfo(token) })
		device := savedTestDevice(t, "15551234567:95@s.whatsapp.net")
		owner := device.GetJID()
		device.Contacts = historyTestContacts{device.Contacts}
		previous := disappearing
		disappearing = newDisappearingStore(db)
		t.Cleanup(func() { disappearing = previous })
		mycli := &MyClient{WAClient: whatsmeow.NewClient(device, nil), userID: userID, token: token, db: db, s: s}
		mycli.initHistorySource(device)
		evt := historySnapshotEvent()
		deleted := make(chan struct{})
		device.Container = historyDeleteBarrier{device.Container, deleted}
		done := make(chan error, 1)
		go func() { done <- device.Delete(context.Background()) }()
		<-deleted
		mycli.myEventHandler(evt)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		checkHistorySnapshot(t, s, userID, owner)
		var data string
		if err := db.Get(&data, db.Rebind("SELECT datajson FROM message_history WHERE user_id=? AND message_id=?"), userID, "hs-in-1"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(data, "SnapshotPeer") {
			t.Fatal("incoming history lost its session contact store")
		}
	})
}
