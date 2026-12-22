package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestSentMessagePublishesRabbitOnce(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	for _, subscription := range []string{"All", "SendMessage", "Message", ""} {
		t.Run("subscription="+subscription, func(t *testing.T) {
			s := makeTestServer(t)
			rabbitEvents := make(chan map[string]interface{}, 8)
			originalPublisher := publishEventToRabbit
			publishEventToRabbit = func(data []byte, token, userID string, queue ...string) {
				var event map[string]interface{}
				if err := json.Unmarshal(data, &event); err != nil {
					t.Error(err)
				}
				rabbitEvents <- event
			}
			t.Cleanup(func() { publishEventToRabbit = originalPublisher })

			webhookEvents := make(chan map[string]interface{}, 8)
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var event map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
					t.Error(err)
				}
				webhookEvents <- event
				w.WriteHeader(http.StatusOK)
			}))
			defer hook.Close()
			const userID, token = "sent-event-user", "sent-event-test-token"
			owner := types.NewJID("100", types.DefaultUserServer)
			client := whatsmeow.NewClient(&store.Device{ID: &owner}, nil)
			mycli := &MyClient{WAClient: client, userID: userID, token: token, db: s.db, s: s}
			userinfocache.SetDefault(token, Values{m: map[string]string{
				"Id": userID, "Token": token, "Name": "Test", "Events": subscription, "Webhook": hook.URL,
			}})
			clientManager.SetWhatsmeowClient(userID, client)
			clientManager.SetMyClient(userID, mycli)
			clientManager.SetHTTPClient(userID, resty.New())
			t.Cleanup(func() {
				userinfocache.Delete(token)
				clientManager.DeleteWhatsmeowClient(userID)
				clientManager.DeleteMyClient(userID)
				clientManager.DeleteHTTPClient(userID)
			})

			s.publishSentMessageEvent(token, userID, userID, types.NewJID("200", types.DefaultUserServer),
				"200", "sent-id", &waE2E.Message{Conversation: proto.String("hello")}, time.Unix(1700000000, 0))
			select {
			case event := <-rabbitEvents:
				if event["type"] != "Message" {
					t.Fatalf("expected legacy Message event in RabbitMQ, got %v", event)
				}
				info := event["event"].(map[string]interface{})["Info"].(map[string]interface{})
				if info["ID"] != "sent-id" || info["IsFromMe"] != true {
					t.Fatalf("unexpected RabbitMQ message info: %v", info)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("API send did not publish to RabbitMQ")
			}

			wantsWebhook := subscription == "All" || subscription == "SendMessage"
			if wantsWebhook {
				select {
				case event := <-webhookEvents:
					if event["type"] != "SendMessage" || event["source"] != "api" {
						t.Fatalf("unexpected webhook event: %v", event)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("subscribed webhook did not receive SendMessage")
				}
			}
			select {
			case event := <-rabbitEvents:
				t.Fatalf("API send published twice to RabbitMQ: %v", event)
			case event := <-webhookEvents:
				t.Fatalf("unexpected or duplicate webhook event: %v", event)
			case <-time.After(200 * time.Millisecond):
			}

			// Ordinary incoming Message events must still reach RabbitMQ.
			if subscription == "All" || subscription == "Message" {
				sendEventWithWebHook(mycli, map[string]interface{}{"type": "Message", "event": "incoming"}, "")
				select {
				case event := <-rabbitEvents:
					if event["type"] != "Message" || event["event"] != "incoming" {
						t.Fatalf("unexpected incoming event: %v", event)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("incoming Message no longer reaches RabbitMQ")
				}
				select {
				case <-webhookEvents:
				case <-time.After(2 * time.Second):
					t.Fatal("incoming Message no longer reaches webhook")
				}
			}
		})
	}
}
