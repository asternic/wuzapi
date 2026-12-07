package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestGroupParticipantChanges(t *testing.T) {
	group := types.NewJID("120363000000000000", types.GroupServer)
	admin := types.NewJID("111", types.HiddenUserServer)
	adminPN := types.NewJID("5511900000000", types.DefaultUserServer)
	evt := &events.GroupInfo{JID: group, Sender: &admin, SenderPN: &adminPN, JoinReason: "invite",
		Join:  []types.JID{types.NewJID("222", types.HiddenUserServer)},
		Leave: []types.JID{types.NewJID("333", types.HiddenUserServer), types.NewJID("444", types.HiddenUserServer)},
	}
	got := groupParticipantChanges(evt)
	if len(got) != 2 || got[0].Action != "join" || got[1].Action != "leave" || len(got[1].Participants) != 2 {
		t.Fatalf("unexpected changes: %+v", got)
	}
	if got[0].Group != group.String() || got[0].Author != admin.String() || got[0].AuthorPN != adminPN.String() || got[0].JoinReason != "invite" || got[1].JoinReason != "" {
		t.Fatalf("metadata: %+v", got)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"action":"leave"`) {
		t.Fatalf("json: %s", b)
	}
	if groupParticipantChanges(&events.GroupInfo{JID: group}) != nil {
		t.Fatal("name/topic-only change must not produce participant changes")
	}
}

func TestGroupParticipantWebhookPreservesRawEvent(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	t.Setenv("WUZAPI_IGNORE_GROUP_EVENTS", "false")
	s := makeTestServer(t)
	received := make(chan map[string]interface{}, 2)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		received <- payload
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()
	const userID, token = "participant-hook-user", "participant-hook-test-token"
	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id": userID, "Name": "Test", "Events": "GroupInfo", "Webhook": hook.URL,
	}})
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() {
		userinfocache.Delete(token)
		clientManager.DeleteHTTPClient(userID)
	})
	mycli := &MyClient{userID: userID, token: token, db: s.db, s: s}
	group := types.NewJID("120363000000000000", types.GroupServer)
	member := types.NewJID("111", types.HiddenUserServer)
	for _, changed := range []bool{true, false} {
		evt := &events.GroupInfo{JID: group, Timestamp: time.Unix(1700000000, 0)}
		if changed {
			evt.Join, evt.Leave, evt.Promote, evt.Demote = []types.JID{member}, []types.JID{member}, []types.JID{member}, []types.JID{member}
		} else {
			evt.Name = &types.GroupName{Name: "Renamed"}
		}
		original, err := json.Marshal(evt)
		if err != nil {
			t.Fatal(err)
		}
		var wantEvent map[string]interface{}
		if err := json.Unmarshal(original, &wantEvent); err != nil {
			t.Fatal(err)
		}
		mycli.myEventHandler(evt)
		select {
		case payload := <-received:
			if payload["type"] != "GroupInfo" || !reflect.DeepEqual(payload["event"], wantEvent) {
				t.Fatalf("raw GroupInfo event changed: %v", payload)
			}
			if !changed {
				if _, exists := payload["groupParticipants"]; exists {
					t.Fatal("name-only update included participant changes")
				}
				continue
			}
			changes, ok := payload["groupParticipants"].([]interface{})
			if !ok || len(changes) != 4 {
				t.Fatalf("missing participant actions: %v", payload)
			}
			for i, action := range []string{"join", "leave", "promote", "demote"} {
				change := changes[i].(map[string]interface{})
				if change["action"] != action || change["group"] != group.String() || !reflect.DeepEqual(change["participants"], []interface{}{member.String()}) {
					t.Fatalf("unexpected participant summary: %v", change)
				}
				if _, exists := change["author"]; exists {
					t.Fatal("missing author should be omitted")
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("GroupInfo webhook did not arrive")
		}
	}
}
