package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type chatStateFixture struct {
	name     string
	event    any
	snapshot bool
}

func chatStateFixtures(chat types.JID, fullSync bool) []chatStateFixture {
	message := &types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, IsGroup: isGroupJID(chat)}}
	return []chatStateFixture{
		{"Archive", &events.Archive{JID: chat, FromFullSync: fullSync}, fullSync},
		{"Pin", &events.Pin{JID: chat, FromFullSync: fullSync}, fullSync},
		{"Mute", &events.Mute{JID: chat, FromFullSync: fullSync}, fullSync},
		{"Star", &events.Star{ChatJID: chat, MessageID: "star-fixture", FromFullSync: fullSync}, fullSync},
		{"DeleteChat", &events.DeleteChat{JID: chat, FromFullSync: fullSync}, fullSync},
		{"ClearChat", &events.ClearChat{JID: chat, FromFullSync: fullSync}, fullSync},
		{"MarkChatAsRead", &events.MarkChatAsRead{JID: chat, FromFullSync: fullSync}, fullSync},
		{"DeleteForMe", &events.DeleteForMe{ChatJID: chat, MessageID: "delete-fixture", FromFullSync: fullSync}, fullSync},
		{"Contact", &events.Contact{JID: chat, FromFullSync: fullSync}, fullSync},
		{"PushName", &events.PushName{JID: types.NewJID("111", types.DefaultUserServer), Message: message, NewPushName: "New name"}, false},
		{"BusinessName", &events.BusinessName{JID: types.NewJID("111", types.DefaultUserServer), Message: message, NewBusinessName: "New business name"}, false},
	}
}

func assertChatStatePayload(t *testing.T, payload map[string]any, fixture chatStateFixture) {
	t.Helper()
	raw, err := json.Marshal(fixture.event)
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if payload["type"] != fixture.name || !reflect.DeepEqual(payload["event"], want) {
		t.Fatalf("event envelope or original payload changed: %v", payload)
	}
}

func TestChatStateEventsAreDelivered(t *testing.T) {
	t.Setenv("WUZAPI_IGNORE_GROUP_EVENTS", "false")
	for _, format := range []string{"json", "form"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("WEBHOOK_FORMAT", format)
			for _, fixture := range chatStateFixtures(types.NewJID("111", types.DefaultUserServer), false) {
				for _, subscription := range []string{fixture.name, "All"} {
					t.Run(fixture.name+"/"+subscription, func(t *testing.T) {
						received := make(chan map[string]any, 4)
						hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							var raw []byte
							if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
								raw, _ = io.ReadAll(r.Body)
							} else {
								if err := r.ParseForm(); err != nil {
									t.Error(err)
								}
								raw = []byte(r.PostForm.Get("jsonData"))
							}
							var payload map[string]any
							if err := json.Unmarshal(raw, &payload); err != nil {
								t.Error(err)
							}
							received <- payload
						}))
						defer hook.Close()
						const token, user = "chat-state-hook-token", "chat-state-hook-user"
						userinfocache.SetDefault(token, Values{m: map[string]string{"Id": user, "Name": "Fixture", "Events": subscription, "Webhook": hook.URL}})
						clientManager.SetHTTPClient(user, resty.New())
						t.Cleanup(func() { deleteCachedUserInfo(token); clientManager.DeleteHTTPClient(user) })
						(&MyClient{userID: user, token: token}).myEventHandler(fixture.event)
						select {
						case payload := <-received:
							assertChatStatePayload(t, payload, fixture)
						case <-time.After(2 * time.Second):
							t.Fatal("event not delivered")
						}
					})
				}
			}
		})
	}
}

// Stdio notifications are synchronous, allowing negative delivery assertions
// without sleeps while exercising the same subscription/dispatch path as HTTP.
func captureChatStateStdout(t *testing.T) *os.File {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "chat-state-notifications")
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = output
	t.Cleanup(func() { os.Stdout = previous; output.Close() })
	return output
}

func chatStateNotification(t *testing.T, output *os.File, client *MyClient, event any) []byte {
	t.Helper()
	offset, err := output.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatal(err)
	}
	client.myEventHandler(event)
	info, err := output.Stat()
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, info.Size()-offset)
	if len(raw) > 0 {
		if _, err := output.ReadAt(raw, offset); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

func TestChatStateEventsRespectFilters(t *testing.T) {
	output := captureChatStateStdout(t)
	const token, user = "chat-state-filter-token", "chat-state-filter-user"
	t.Cleanup(func() { deleteCachedUserInfo(token) })
	client := &MyClient{userID: user, token: token, s: &server{mode: Stdio}}
	direct, group := types.NewJID("111", types.DefaultUserServer), types.NewJID("120363000000000000", types.GroupServer)
	for _, scenario := range []struct {
		name, subscription           string
		chat                         types.JID
		ignoreGroups, fullSync, drop bool
	}{
		{"snapshots", "All", direct, false, true, false},
		{"unsubscribed", "Message", direct, false, false, true},
		{"group-filter", "All", group, true, false, true},
		{"direct-with-group-filter", "All", direct, true, false, false},
		{"groups-without-filter", "All", group, false, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("WUZAPI_IGNORE_GROUP_EVENTS", map[bool]string{true: "true", false: "false"}[scenario.ignoreGroups])
			userinfocache.SetDefault(token, Values{m: map[string]string{"Id": user, "Events": scenario.subscription}})
			for _, fixture := range chatStateFixtures(scenario.chat, scenario.fullSync) {
				t.Run(fixture.name, func(t *testing.T) {
					if !isValidEventType(fixture.name) {
						t.Fatal("event is not a valid subscription")
					}
					raw := chatStateNotification(t, output, client, fixture.event)
					if scenario.drop || fixture.snapshot {
						if len(raw) != 0 {
							t.Fatalf("filtered event delivered: %s", raw)
						}
						return
					}
					var notification struct {
						JSONRPC string         `json:"jsonrpc"`
						Method  string         `json:"method"`
						Params  map[string]any `json:"params"`
					}
					if err := json.Unmarshal(raw, &notification); err != nil {
						t.Fatalf("invalid notification %s: %v", raw, err)
					}
					if notification.JSONRPC != "2.0" || notification.Method != fixture.name {
						t.Fatal("wrong notification method")
					}
					assertChatStatePayload(t, notification.Params, fixture)
				})
			}
		})
	}
}

func TestContactPrivacyDoesNotGenerateNameChangeEvents(t *testing.T) {
	device := &store.Device{}
	applyContactPrivacy(device, true)
	wa := whatsmeow.NewClient(device, nil)
	// Name updates must honor the upstream no-op store's changed=false result.
	wa.AddEventHandler(func(event any) { t.Errorf("unexpected name event with discarded contact store: %T", event) })
	jid := types.NewJID("111", types.DefaultUserServer)
	wa.DangerousInternals().UpdatePushName(t.Context(), jid, types.EmptyJID, nil, "New name")
	wa.DangerousInternals().UpdateBusinessName(t.Context(), jid, types.EmptyJID, nil, "New business name")
}
