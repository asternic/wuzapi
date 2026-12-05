package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/patrickmn/go-cache"
	"go.mau.fi/whatsmeow/types"
)

// A poll vote is also delivered as its own PollVote event, so a session that
// does not subscribe to Message still learns the vote.
func TestPollVoteEventIsDeliveredToItsOwnSubscribers(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	oldEnabled := *webhookRetryEnabled
	*webhookRetryEnabled = false
	t.Cleanup(func() { *webhookRetryEnabled = oldEnabled })

	received := make(chan map[string]interface{}, 4)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("webhook body is not JSON: %v", err)
		}
		received <- payload
	}))
	defer endpoint.Close()

	const userID, token = "poll-vote-user", "poll-vote-token"
	clientManager.SetHTTPClient(userID, resty.New())
	t.Cleanup(func() { clientManager.DeleteHTTPClient(userID); userinfocache.Delete(token) })
	setEvents := func(subscribed string) {
		userinfocache.Set(token, Values{m: map[string]string{
			"Id": userID, "Token": token, "Webhook": endpoint.URL, "Events": subscribed,
		}}, cache.NoExpiration)
	}
	client := &MyClient{userID: userID, token: token, s: &server{}}

	chat := types.NewJID("120363000000000000", types.GroupServer)
	voter := types.NewJID("5511999999999", types.DefaultUserServer)
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: voter},
		Timestamp:     time.Unix(1700000000, 0),
	}
	vote := map[string]interface{}{
		"pollCreationMsgID": "POLL1",
		"selectedOptions":   []string{"Yes"},
		"selectedHashesB64": []string{"aGFzaA=="},
	}

	setEvents("PollVote")
	sendEventWithWebHook(client, pollVoteEvent(info, vote), "")
	select {
	case got := <-received:
		want := map[string]interface{}{
			"type":              "PollVote",
			"pollCreationMsgID": "POLL1",
			"chat":              chat.String(),
			"sender":            voter.String(),
			"isFromMe":          false,
			"timestamp":         float64(1700000000),
			"selectedOptions":   []interface{}{"Yes"},
			"selectedHashesB64": []interface{}{"aGFzaA=="},
			"event":             nil,
			"userID":            userID,
			"instanceName":      "",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("PollVote payload = %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no PollVote webhook")
	}

	setEvents("Message")
	sendEventWithWebHook(client, pollVoteEvent(info, vote), "")
	select {
	case got := <-received:
		t.Fatalf("a Message-only session received %v", got)
	case <-time.After(200 * time.Millisecond):
	}
}
