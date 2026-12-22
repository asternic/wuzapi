package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type pnLookupStore struct {
	store.LIDStore
	lookup func(context.Context, types.JID) (types.JID, error)
}

func (s pnLookupStore) GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error) {
	return s.lookup(ctx, lid)
}

func TestUserPNIsolation(t *testing.T) {
	s := makeTestServer(t)
	container, err := sqlstore.New(t.Context(), "sqlite", filepath.Join(t.TempDir(), "shared.db")+"?_pragma=foreign_keys(1)", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { container.Close() })
	lid := types.NewJID("456", types.HiddenUserServer)
	pn := types.NewJID("123", types.DefaultUserServer)
	if err := container.LIDMap.PutLIDMapping(t.Context(), lid, pn); err != nil {
		t.Fatal(err)
	}
	setup := func(user, owner string) *MyClient {
		token := "test-pn-" + user
		if _, err := s.db.Exec("INSERT INTO users (id,name,token) VALUES ($1,$2,$3)", user, user, token); err != nil {
			t.Fatal(err)
		}
		d := container.NewDevice()
		id := types.NewJID(owner, types.DefaultUserServer)
		d.ID = &id
		d.LIDs = container.LIDMap
		d.Contacts = sqlstore.NewSQLStore(container, id)
		c := &MyClient{userID: user, token: token, db: s.db, s: s, WAClient: whatsmeow.NewClient(d, nil)}
		clientManager.SetWhatsmeowClient(user, c.WAClient)
		clientManager.SetMyClient(user, c)
		t.Cleanup(func() {
			clientManager.DeleteMyClient(user)
			clientManager.DeleteWhatsmeowClient(user)
			userinfocache.Delete(token)
			lastMessageCache.Delete(user)
		})
		return c
	}
	a, b := setup("pn-a", "100"), setup("pn-b", "200")
	check := func(c *MyClient, input string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/user/pn/"+input, nil)
		req.Header.Set("token", c.token)
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		if w.Code != status || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("HTTP %s %s: %d %s", c.userID, input, w.Code, w.Body.String())
		}
		rpc := executeRequest(t, s, newRequest("pn", "user.pn", map[string]any{"token": c.token, "lid": input}).toJSON(t))
		if status != 200 {
			assertJSONRPC20Error(t, rpc, "pn", float64(status))
			raw, _ := json.Marshal(rpc)
			for _, secret := range []string{"private database details", "@s.whatsapp.net"} {
				if strings.Contains(w.Body.String(), secret) || strings.Contains(string(raw), secret) {
					t.Fatal("error exposed sensitive data")
				}
			}
			return
		}
		want := map[string]any{"lid": lid.String(), "pn": pn.String()}
		var body struct {
			Success bool
			Code    int
			Data    map[string]any
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !body.Success || body.Code != 200 || !reflect.DeepEqual(body.Data, want) {
			t.Fatalf("unexpected HTTP body %s", w.Body.String())
		}
		if result := assertJSONRPC20Success(t, rpc, "pn"); !reflect.DeepEqual(result, want) {
			t.Fatalf("unexpected stdio result %v", result)
		}
	}
	for _, input := range []string{"abc@lid", "456", "456:1@lid", "456@lid@extra", "456@s.whatsapp.net", "+456@lid", "456@g.us"} {
		check(a, input, 400)
	}
	for _, input := range []any{"../info", "456@lid?x", "456@lid#x", "456%40lid", "456@lid/extra", 456} {
		rpc := executeRequest(t, s, newRequest("invalid", "user.pn", map[string]any{"token": a.token, "lid": input}).toJSON(t))
		assertJSONRPC20Error(t, rpc, "invalid", 400)
	}
	check(a, lid.String(), 404)
	a.myEventHandler(&events.Message{Info: types.MessageInfo{ID: "test-message", MessageSource: types.MessageSource{Chat: lid, Sender: lid, SenderAlt: pn}}, Message: &waE2E.Message{Conversation: proto.String("hello")}})
	check(a, lid.String(), 200)
	// Neither the shared database, a LID alone, nor a store-enriched alternate is proof.
	b.observedPhones.observe(types.MessageSource{Sender: lid})
	b.observedPhones.observe(types.MessageSource{Sender: pn, SenderAlt: lid})
	check(b, lid.String(), 404)
	b.observedPhones.observe(types.MessageSource{IsFromMe: true, Chat: lid, RecipientAlt: pn})
	check(b, lid.String(), 200)
	b.observedPhones.clear()
	check(b, lid.String(), 404)
	a.WAClient.Store.LIDs = pnLookupStore{lookup: func(context.Context, types.JID) (types.JID, error) {
		return types.EmptyJID, errors.New("private database details")
	}}
	check(a, lid.String(), 500)
	a.WAClient.Store.LIDs = nil
	check(a, lid.String(), 500)
	a.WAClient.Store.LIDs = &stubLIDStore{}
	check(a, lid.String(), 404)
	a.WAClient.Store.LIDs = &stubLIDStore{pnByLID: map[types.JID]types.JID{lid: types.NewJID("987", types.DefaultUserServer)}}
	check(a, lid.String(), 404)
	// Replace both registrations while a lookup is in flight.
	replacement := &MyClient{userID: a.userID, token: a.token, WAClient: whatsmeow.NewClient(&store.Device{LIDs: container.LIDMap}, nil)}
	a.WAClient.Store.LIDs = pnLookupStore{lookup: func(context.Context, types.JID) (types.JID, error) {
		clientManager.SetWhatsmeowClient(a.userID, replacement.WAClient)
		clientManager.SetMyClient(a.userID, replacement)
		return pn, nil
	}}
	check(a, lid.String(), 404)
	check(replacement, lid.String(), 404)
}

func TestSessionPhonesBoundedAndConcurrent(t *testing.T) {
	var p sessionPhones
	observe := func(i int) {
		p.observe(types.MessageSource{Sender: types.NewJID(strconv.Itoa(i), types.HiddenUserServer), SenderAlt: types.NewJID("123", types.DefaultUserServer)})
	}
	for i := 0; i <= maxSessionPhones; i++ {
		observe(i)
	}
	if len(p.byLID) != maxSessionPhones || p.get("0") != "" || p.get("1") != "123" {
		t.Fatal("unexpected cache eviction")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 100 {
				observe(i)
				p.get("1")
				p.clear()
			}
		})
	}
	wg.Wait()
}
