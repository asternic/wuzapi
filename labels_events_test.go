package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// The handlers already exist in main. Preserve every label action field through
// the actual JSON/form webhook path, including removals whose value is false.
func TestLabelEventsAreDelivered(t *testing.T) {
	t.Setenv("WUZAPI_IGNORE_GROUP_EVENTS", "false")
	chat := types.NewJID("111", types.DefaultUserServer)
	timestamp := time.Unix(1700000000, 0).UTC()
	cases := []struct {
		name, kind string
		event      any
	}{
		{"label edited", "LabelEdit", &events.LabelEdit{LabelID: "label-1", Timestamp: timestamp, Action: &waSyncAction.LabelEditAction{Name: proto.String("Support"), Color: proto.Int32(3), Deleted: proto.Bool(false)}}},
		{"label deleted", "LabelEdit", &events.LabelEdit{LabelID: "label-1", Timestamp: timestamp, Action: &waSyncAction.LabelEditAction{Deleted: proto.Bool(true)}}},
		{"chat label added", "LabelAssociationChat", &events.LabelAssociationChat{JID: chat, LabelID: "label-1", Timestamp: timestamp, Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(true)}}},
		{"chat label removed", "LabelAssociationChat", &events.LabelAssociationChat{JID: chat, LabelID: "label-1", Timestamp: timestamp, Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(false)}}},
		{"message label added", "LabelAssociationMessage", &events.LabelAssociationMessage{JID: chat, LabelID: "label-1", MessageID: "message-1", Timestamp: timestamp, Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(true)}}},
		{"message label removed", "LabelAssociationMessage", &events.LabelAssociationMessage{JID: chat, LabelID: "label-1", MessageID: "message-1", Timestamp: timestamp, Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(false)}}},
	}
	for _, format := range []string{"json", "form"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("WEBHOOK_FORMAT", format)
			for _, tc := range cases {
				for _, subscription := range []string{tc.kind, "All"} {
					t.Run(tc.name+"/"+subscription, func(t *testing.T) {
						received := make(chan map[string]any, 1)
						hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							var raw []byte
							if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
								var err error
								raw, err = io.ReadAll(r.Body)
								if err != nil {
									t.Error(err)
									w.WriteHeader(http.StatusBadRequest)
									return
								}
							} else {
								if err := r.ParseForm(); err != nil {
									t.Error(err)
									w.WriteHeader(http.StatusBadRequest)
									return
								}
								raw = []byte(r.PostForm.Get("jsonData"))
							}
							var payload map[string]any
							if err := json.Unmarshal(raw, &payload); err != nil {
								t.Error(err)
								w.WriteHeader(http.StatusBadRequest)
								return
							}
							received <- payload
						}))
						defer hook.Close()
						const user, token = "label-payload-user", "label-payload-token"
						userinfocache.SetDefault(token, Values{m: map[string]string{"Id": user, "Name": "Fixture", "Events": subscription, "Webhook": hook.URL}})
						clientManager.SetHTTPClient(user, resty.New())
						t.Cleanup(func() { deleteCachedUserInfo(token); clientManager.DeleteHTTPClient(user) })
						(&MyClient{userID: user, token: token}).myEventHandler(tc.event)
						select {
						case payload := <-received:
							assertChatStatePayload(t, payload, chatStateFixture{name: tc.kind, event: tc.event})
						case <-time.After(2 * time.Second):
							t.Fatal("label webhook not delivered")
						}
					})
				}
			}
		})
	}
}
