package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/patrickmn/go-cache"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// App state events were dropped by the event handler's default branch. Each one
// must reach the webhook under its own type, and a session must be able to
// subscribe to it by that name.
func TestAppStateEventsReachTheWebhook(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	oldEnabled := *webhookRetryEnabled
	*webhookRetryEnabled = false
	t.Cleanup(func() { *webhookRetryEnabled = oldEnabled })

	received := make(chan string, 32)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("webhook body is not JSON: %v", err)
		}
		received <- payload.Type
	}))
	defer endpoint.Close()

	cases := []struct {
		name string
		evt  any
	}{
		{"Star", &events.Star{}},
		{"LabelEdit", &events.LabelEdit{}},
		{"LabelAssociationChat", &events.LabelAssociationChat{}},
		{"LabelAssociationMessage", &events.LabelAssociationMessage{}},
		{"MarkChatAsRead", &events.MarkChatAsRead{}},
		{"DeleteForMe", &events.DeleteForMe{}},
		{"DeleteChat", &events.DeleteChat{}},
		{"ClearChat", &events.ClearChat{}},
		{"Archive", &events.Archive{}},
		{"Pin", &events.Pin{}},
		{"Mute", &events.Mute{}},
		{"Contact", &events.Contact{}},
		{"PushName", &events.PushName{}},
		{"CallReject", &events.CallReject{}},
	}

	const userID, token = "app-state-user", "app-state-token"
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() { clientManager.DeleteHTTPClient(userID); userinfocache.Delete(token) })
	setEvents := func(subscribed string) {
		userinfocache.Set(token, Values{m: map[string]string{
			"Id": userID, "Token": token, "Webhook": endpoint.URL, "Events": subscribed,
		}}, cache.NoExpiration)
	}
	client := &MyClient{userID: userID, token: token, s: &server{}}

	expectType := func(t *testing.T, want string) {
		t.Helper()
		select {
		case got := <-received:
			if got != want {
				t.Fatalf("webhook type = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no webhook for %s", want)
		}
	}
	expectNone := func(t *testing.T) {
		t.Helper()
		select {
		case got := <-received:
			t.Fatalf("unexpected webhook %q", got)
		case <-time.After(200 * time.Millisecond):
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !isValidEventType(tc.name) {
				t.Fatalf("%s is not a supported event type", tc.name)
			}
			setEvents(tc.name)
			client.myEventHandler(tc.evt)
			expectType(t, tc.name)
		})
	}

	t.Run("a session only gets the types it subscribed to", func(t *testing.T) {
		setEvents("Star")
		client.myEventHandler(&events.Pin{})
		expectNone(t)
	})

	t.Run("All includes app state events", func(t *testing.T) {
		setEvents("All")
		client.myEventHandler(&events.Archive{})
		expectType(t, "Archive")
	})
}

func TestAdditionalAppStateEventsRespectExistingFilters(t *testing.T) {
	output := captureChatStateStdout(t)
	const token, user = "label-filter-token", "label-filter-user"
	userinfocache.SetDefault(token, Values{m: map[string]string{"Id": user, "Events": "All"}})
	t.Cleanup(func() { deleteCachedUserInfo(token) })
	client := &MyClient{userID: user, token: token, s: &server{mode: Stdio}}
	direct, group := types.NewJID("111", types.DefaultUserServer), types.NewJID("120363000000000000", types.GroupServer)
	t.Setenv("WUZAPI_IGNORE_GROUP_EVENTS", "true")
	for _, tc := range []struct {
		name  string
		event any
		drop  bool
	}{
		{"label snapshot", &events.LabelEdit{FromFullSync: true}, true},
		{"chat label snapshot", &events.LabelAssociationChat{FromFullSync: true}, true},
		{"message label snapshot", &events.LabelAssociationMessage{FromFullSync: true}, true},
		{"group chat label", &events.LabelAssociationChat{JID: group}, true},
		{"group message label", &events.LabelAssociationMessage{JID: group}, true},
		{"label edit", &events.LabelEdit{}, false},
		{"direct chat label", &events.LabelAssociationChat{JID: direct}, false},
		{"direct message label", &events.LabelAssociationMessage{JID: direct}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := chatStateNotification(t, output, client, tc.event)
			if tc.drop {
				if len(raw) != 0 {
					t.Fatalf("filtered label event delivered: %s", raw)
				}
				return
			}
			if len(raw) == 0 {
				t.Fatal("non-group label event was dropped")
			}
		})
	}
}
