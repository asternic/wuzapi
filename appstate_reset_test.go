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
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestAppStateResetCollections(t *testing.T) {
	collections, err := appStateResetCollections(strings.NewReader(`{"Collections":["regular_low","regular_high","regular_low"],"Confirm":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []appstate.WAPatchName{appstate.WAPatchRegularLow, appstate.WAPatchRegularHigh}; !reflect.DeepEqual(collections, want) {
		t.Fatalf("got %v, want %v", collections, want)
	}
	all := `{"Collections":["critical_block","critical_unblock_low","regular_high","regular","regular_low"],"Confirm":true}`
	if collections, err = appStateResetCollections(strings.NewReader(all)); err != nil || len(collections) != len(appstate.AllPatchNames) {
		t.Fatalf("all collections: %v %v", collections, err)
	}

	for body, wantErr := range map[string]string{
		`{"Confirm":true}`:                                      "Collections is required",
		`{"Collections":[],"Confirm":true}`:                     "Collections is required",
		`{"Collections":null,"Confirm":true}`:                   "Collections is required",
		`{"Collections":["regular_low","nope"],"Confirm":true}`: `unknown collection "nope"`,
		`{"Collections":[""],"Confirm":true}`:                   `unknown collection ""`,
		`{"Collections":["REGULAR_LOW"],"Confirm":true}`:        `unknown collection "REGULAR_LOW"`,
		`{"Collections":["regular_low"]}`:                       "logs out every linked device",
		`{"Collections":["regular_low"],"Confirm":false}`:       "logs out every linked device",
		`{"Collections":["regular_low"],"Confirm":"true"}`:      "invalid payload",
		`{"Collections":"regular_low","Confirm":true}`:          "invalid payload",
		`{"Collections":["regular_low"],"Confirm":true,"X":1}`:  "invalid payload",
		`{"Collections":["regular_low"],"Confirm":true} {}`:     "one JSON object",
		``: "invalid payload",
	} {
		_, err := appStateResetCollections(strings.NewReader(body))
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: got %v, want %q", body, err, wantErr)
		}
	}
	_, err = appStateResetCollections(strings.NewReader(`{"Collections":["nope"],"Confirm":true}`))
	if err == nil || !strings.Contains(err.Error(), "critical_block, critical_unblock_low, regular_high, regular, regular_low") {
		t.Fatalf("unknown collection error should list the valid names: %v", err)
	}
}

func TestResetAppStateHandler(t *testing.T) {
	s := makeTestServer(t)
	serve := func(send appStateResetSender, body string) (*httptest.ResponseRecorder, map[string]interface{}) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/session/appstate/reset", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": "reset-user"}}))
		rr := httptest.NewRecorder()
		s.ResetAppState(send)(rr, req)
		var envelope map[string]interface{}
		if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode response: %v (%s)", err, rr.Body.String())
		}
		return rr, envelope
	}

	calls := 0
	var gotUser string
	var gotCollections []appstate.WAPatchName
	send := func(ctx context.Context, userID string, collections []appstate.WAPatchName) (whatsmeow.SendResponse, error) {
		calls++
		gotUser, gotCollections = userID, collections
		if _, ok := ctx.Deadline(); !ok {
			t.Error("send context has no deadline")
		}
		return whatsmeow.SendResponse{ID: "RESET-1"}, nil
	}

	for _, body := range []string{`{}`, `{"Collections":["regular_low"]}`, `{"Collections":["regular_low"],"Confirm":false}`, `{"Collections":["bogus"],"Confirm":true}`} {
		rr, _ := serve(send, body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d %s", body, rr.Code, rr.Body.String())
		}
	}
	if calls != 0 {
		t.Fatal("invalid request was sent")
	}

	rr, envelope := serve(send, `{"Collections":["regular_low","regular_high","regular_low"],"Confirm":true}`)
	if rr.Code != http.StatusOK || envelope["success"] != true {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if calls != 1 || gotUser != "reset-user" || !reflect.DeepEqual(gotCollections, []appstate.WAPatchName{appstate.WAPatchRegularLow, appstate.WAPatchRegularHigh}) {
		t.Fatalf("dispatched %d times for %q with %v", calls, gotUser, gotCollections)
	}
	data := envelope["data"].(map[string]interface{})
	if data["Id"] != "RESET-1" || !reflect.DeepEqual(data["Collections"], []interface{}{"regular_low", "regular_high"}) || !strings.Contains(data["Details"].(string), "log out all linked devices") {
		t.Fatalf("unexpected data: %v", data)
	}

	rr, envelope = serve(func(context.Context, string, []appstate.WAPatchName) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, errors.New("not connected")
	}, `{"Collections":["regular_low"],"Confirm":true}`)
	if rr.Code != http.StatusInternalServerError || envelope["success"] != false || !strings.Contains(envelope["error"].(string), "not connected") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
}

func TestSendAppStateResetRequiresLoggedInConnectedClient(t *testing.T) {
	prevSender := sendPeerMessageWithRecovery
	sendPeerMessageWithRecovery = func(string, messageSender, context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		t.Fatal("reset sent without a logged-in, connected client")
		return whatsmeow.SendResponse{}, nil
	}
	t.Cleanup(func() { sendPeerMessageWithRecovery = prevSender })

	userID := "reset-precondition-user"
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	ownAD := types.JID{User: "5511000000000", Device: 4, Server: types.DefaultUserServer}
	for _, tc := range []struct {
		client  *whatsmeow.Client
		wantErr string
	}{
		{nil, "no session"},
		{&whatsmeow.Client{Store: &store.Device{}}, "not logged in"},
		{&whatsmeow.Client{Store: &store.Device{ID: &ownAD}}, "not connected"},
	} {
		if tc.client == nil {
			clientManager.DeleteWhatsmeowClient(userID)
		} else {
			clientManager.SetWhatsmeowClient(userID, tc.client)
		}
		_, err := sendAppStateReset(context.Background(), userID, []appstate.WAPatchName{appstate.WAPatchRegularLow})
		if err == nil || err.Error() != tc.wantErr {
			t.Fatalf("got %v, want %q", err, tc.wantErr)
		}
	}
}

func TestAppStateResetRoute(t *testing.T) {
	testFeatureRoute(t, "/session/appstate/reset", "session.appstate.reset", `{"Collections":["regular_low"],"Confirm":true}`)
}
