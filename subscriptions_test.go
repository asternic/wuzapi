package main

import (
	"testing"

	"github.com/patrickmn/go-cache"
)

func TestUpdateAndGetUserSubscriptionsFromCache(t *testing.T) {
	s := makeTestServer(t)
	const token = "sub-token"
	const userID = "sub-user"

	// Seed the cache exactly as the connect/webhook handlers do.
	userinfocache.Set(token, Values{m: map[string]string{"Id": userID, "Events": "Message,ReadReceipt"}}, cache.NoExpiration)
	t.Cleanup(func() { userinfocache.Delete(token) })

	mycli := &MyClient{userID: userID, token: token, db: s.db}
	info, ok := mycli.currentUserInfo()
	if !ok {
		t.Fatal("missing session settings")
	}
	got := userSubscriptions(info.Get("Events"))
	want := []string{"Message", "ReadReceipt"}
	if len(got) != len(want) {
		t.Fatalf("subscriptions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("subscriptions[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Unsupported event names must be filtered out.
	userinfocache.Set(token, Values{m: map[string]string{"Id": userID, "Events": "Message,NotAReal Event"}}, cache.NoExpiration)
	info, ok = mycli.currentUserInfo()
	if !ok {
		t.Fatal("missing updated session settings")
	}
	got = userSubscriptions(info.Get("Events"))
	if len(got) != 1 || got[0] != "Message" {
		t.Errorf("unsupported events not filtered: got %v, want [Message]", got)
	}
}
