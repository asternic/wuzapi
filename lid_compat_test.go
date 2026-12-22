package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

type failingLookup struct{ store.LIDStore }

func (failingLookup) GetLIDForPN(context.Context, types.JID) (types.JID, error) {
	return types.EmptyJID, errors.New("private storage details")
}

func TestUserLIDTransports(t *testing.T) {
	s := makeTestServer(t)
	const user, token = "lid-compat", "lid-compat-test"
	if _, err := s.db.Exec("INSERT INTO users (id,name,token) VALUES ($1,$2,$3)", user, user, token); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(user) })
	pn := types.NewJID("123", types.DefaultUserServer)
	lid := types.NewJID("456", types.HiddenUserServer)
	cached := &stubLIDStore{lidByPN: map[types.JID]types.JID{pn: lid}}
	for _, tc := range []struct {
		input  string
		store  store.LIDStore
		status int
		want   string
	}{
		{"123", cached, 200, pn.String()}, {"+123", cached, 200, pn.String()}, {pn.String(), cached, 200, pn.String()},
		{lid.String(), nil, 200, lid.String()}, {lid.String(), failingLookup{}, 200, lid.String()},
		{"789", cached, 404, ""}, {"123", nil, 500, ""}, {"123", failingLookup{}, 500, ""},
		{"abc@lid", cached, 400, ""}, {"123@g.us", cached, 400, ""}, {"123@lid@other", cached, 400, ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			clientManager.SetWhatsmeowClient(user, whatsmeow.NewClient(&store.Device{LIDs: tc.store}, nil))
			req := httptest.NewRequest(http.MethodGet, "/user/lid/"+tc.input, nil)
			req.Header.Set("token", token)
			w := httptest.NewRecorder()
			s.router.ServeHTTP(w, req)
			if w.Code != tc.status || strings.Contains(w.Body.String(), "private storage details") {
				t.Fatalf("HTTP %d %s", w.Code, w.Body.String())
			}
			rpc := executeRequest(t, s, newRequest("lookup", "user.lid", map[string]interface{}{"jid": tc.input, "token": token}).toJSON(t))
			if tc.status != 200 {
				assertJSONRPC20Error(t, rpc, "lookup", float64(tc.status))
				return
			}
			var envelope struct {
				Data    map[string]any
				Success bool
				Code    int
			}
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"jid": tc.want, "lid": lid.String()}
			result := assertJSONRPC20Success(t, rpc, "lookup")
			if !envelope.Success || envelope.Code != 200 || !reflect.DeepEqual(envelope.Data, want) || !reflect.DeepEqual(result, want) {
				t.Fatalf("HTTP %v, stdio %v, want %v", envelope, result, want)
			}
		})
	}
	for method, params := range map[string]map[string]any{
		"session.pairphone": {"Phone": "456@lid"},
		"user.check":        {"Phone": []string{"123", "456@lid"}},
		"user.block":        {"JID": "abc@lid"},
		"user.unblock":      {"Phone": "456@lid@extra"},
		"chat.markread":     {"Chat": "abc@lid", "Id": []string{"message"}},
		"chat.markplayed":   {"ChatPhone": "123@g.us", "SenderPhone": "abc@lid", "Id": []string{"message"}},
		"chat.archive":      {"jid": "abc@lid"},
	} {
		params["token"] = token
		rpc := executeRequest(t, s, newRequest(method, method, params).toJSON(t))
		assertJSONRPC20Error(t, rpc, method, 400)
	}
}

func TestLIDCompatibility(t *testing.T) {
	for _, input := range []string{"123", "+123", "123@s.whatsapp.net", "456@lid", "456:2@lid"} {
		jid, ok := parseJID(input)
		if !ok {
			t.Fatal(input)
		}
		if strings.HasSuffix(input, "@lid") {
			if jid.String() != input {
				t.Fatal(jid)
			}
			if _, ok := phoneOnlyInput(input); ok {
				t.Fatal(input)
			}
		} else if jid.String() != "123@s.whatsapp.net" {
			t.Fatal(jid)
		}
	}
	for _, input := range []string{"abc@lid", "456:65536@lid", "456@lid@extra"} {
		if _, err := resolveMessageRecipient(context.Background(), nil, input); err == nil {
			t.Fatal(input)
		}
	}
	got := mergeMentionJIDs([]string{"456@lid"}, "@456 @123")
	if !reflect.DeepEqual(got, []string{"456@lid", "123@s.whatsapp.net"}) {
		t.Fatal(got)
	}
}

// Inspect the peer operation that would go to the linked primary device.
func TestPeerRequestIdentifiers(t *testing.T) {
	s := makeTestServer(t)
	const user, token = "lid-peer", "lid-peer-test"
	if _, err := s.db.Exec("INSERT INTO users (id,name,token) VALUES ($1,$2,$3)", user, user, token); err != nil {
		t.Fatal(err)
	}
	owner := types.NewJID("999", types.DefaultUserServer)
	clientManager.SetWhatsmeowClient(user, &whatsmeow.Client{Store: &store.Device{ID: &owner}})
	original := sendPeerMessageWithRecovery
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(user); sendPeerMessageWithRecovery = original })
	var sent *waE2E.Message
	sendPeerMessageWithRecovery = func(_ string, _ messageSender, _ context.Context, _ types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sent = msg
		return whatsmeow.SendResponse{}, nil
	}
	for input, want := range map[string]string{"123": "123@s.whatsapp.net", "+123": "123@s.whatsapp.net", "123@s.whatsapp.net": "123@s.whatsapp.net", "456@lid": "456@lid"} {
		t.Run(input, func(t *testing.T) {
			invoke := func(method string, params map[string]any) {
				sent = nil
				params["token"] = token
				resp := executeRequest(t, s, newRequest("peer", method, params).toJSON(t))
				assertJSONRPC20Success(t, resp, "peer")
				if sent == nil {
					t.Fatal("no peer operation")
				}
			}
			invoke("session.history", map[string]any{"chat_jid": input, "count": 5})
			op := sent.GetProtocolMessage().GetPeerDataOperationRequestMessage()
			if got := op.GetHistorySyncOnDemandRequest().GetChatJID(); got != want {
				t.Fatalf("history chat %s, want %s", got, want)
			}
			invoke("chat.request-unavailable-message", map[string]any{"chat": "777@g.us", "sender": input, "id": "msg"})
			op = sent.GetProtocolMessage().GetPeerDataOperationRequestMessage()
			if got := op.GetPlaceholderMessageResendRequest()[0].GetMessageKey().GetParticipant(); got != want {
				t.Fatalf("participant %s, want %s", got, want)
			}
		})
	}
}
