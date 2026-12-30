package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestBrazilianVariants(t *testing.T) {
	cases := map[string][]string{
		"5511987654321": {"5511987654321", "551187654321"},
		"551187654321":  {"551187654321", "5511987654321"},
		"551132221234":  nil, // landline
		"5511932221234": nil, // 9 + landline-like digit
		"14155550100":   nil,
		"5501987654321": nil,
	}
	for in, want := range cases {
		got := brazilianVariants(in)
		if len(got) != len(want) || (len(got) == 2 && (got[0] != want[0] || got[1] != want[1])) {
			t.Errorf("%s: got %v want %v", in, got, want)
		}
	}
}

func TestResolveBrazilianNumber(t *testing.T) {
	brNumberCache.Flush()
	calls := 0
	onlyOld := func(_ context.Context, q []string) ([]types.IsOnWhatsAppResponse, error) {
		calls++
		var out []types.IsOnWhatsAppResponse
		for _, v := range q {
			user := v[1:]
			out = append(out, types.IsOnWhatsAppResponse{Query: v, JID: types.NewJID(user, types.DefaultUserServer), IsIn: user == "551187654321"})
		}
		return out, nil
	}
	got := resolveBrazilianNumber(context.Background(), onlyOld, types.NewJID("5511987654321", types.DefaultUserServer))
	if got.User != "551187654321" {
		t.Fatalf("13-digit form not corrected: %s", got)
	}
	// Both forms are now cached: no further queries.
	resolveBrazilianNumber(context.Background(), onlyOld, types.NewJID("551187654321", types.DefaultUserServer))
	resolveBrazilianNumber(context.Background(), onlyOld, types.NewJID("5511987654321", types.DefaultUserServer))
	if calls != 1 {
		t.Fatalf("expected 1 query, got %d", calls)
	}

	brNumberCache.Flush()
	failing := func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) {
		return nil, errors.New("offline")
	}
	in := types.NewJID("5511999990000", types.DefaultUserServer)
	if got := resolveBrazilianNumber(context.Background(), failing, in); got != in {
		t.Fatalf("failure must keep the given number, got %s", got)
	}
	none := func(_ context.Context, q []string) ([]types.IsOnWhatsAppResponse, error) { return nil, nil }
	if got := resolveBrazilianNumber(context.Background(), none, in); got != in {
		t.Fatalf("unknown number must be kept, got %s", got)
	}
	// Current WhatsApp behavior: a single answer carrying only the LID.
	brNumberCache.Flush()
	accountLID := types.NewJID("100000000000001", types.HiddenUserServer)
	lidOnly := func(_ context.Context, q []string) ([]types.IsOnWhatsAppResponse, error) {
		return []types.IsOnWhatsAppResponse{{Query: q[0], JID: accountLID, IsIn: true}}, nil
	}
	if got := resolveBrazilianNumber(context.Background(), lidOnly, types.NewJID("5511987654321", types.DefaultUserServer)); got != accountLID {
		t.Fatalf("LID answer must be used, got %s", got)
	}
	if got := resolveBrazilianNumber(context.Background(), lidOnly, types.NewJID("551187654321", types.DefaultUserServer)); got != accountLID {
		t.Fatalf("cached LID must serve the other form, got %s", got)
	}
	lid := types.NewJID("123456789012345", types.HiddenUserServer)
	if got := resolveBrazilianNumber(context.Background(), onlyOld, lid); got != lid {
		t.Fatalf("LID must be untouched, got %s", got)
	}
}

func TestResolveBrazilianNumberPrefersCallerVariantWithLIDResponses(t *testing.T) {
	brNumberCache.Flush()
	lid12 := types.NewJID("100000000000012", types.HiddenUserServer)
	lid13 := types.NewJID("100000000000013", types.HiddenUserServer)
	pn12 := types.NewJID("551187654321", types.DefaultUserServer)
	pn13 := types.NewJID("5511987654321", types.DefaultUserServer)

	// Return the 12-digit account first even though caller asked for 13-digit.
	dualAccounts := func(_ context.Context, _ []string) ([]types.IsOnWhatsAppResponse, error) {
		return []types.IsOnWhatsAppResponse{
			{Query: "+551187654321", JID: lid12, PhoneNumber: pn12, IsIn: true},
			{Query: "+5511987654321", JID: lid13, PhoneNumber: pn13, IsIn: true},
		}, nil
	}

	got13 := resolveBrazilianNumber(context.Background(), dualAccounts, pn13)
	if got13 != lid13 {
		t.Fatalf("caller asked for 13-digit form; got %s, want %s", got13, lid13)
	}

	// Cache must not poison the 12-digit form with the 13-digit account.
	got12 := resolveBrazilianNumber(context.Background(), dualAccounts, pn12)
	if got12 != lid12 {
		t.Fatalf("12-digit form was poisoned in cache; got %s, want %s", got12, lid12)
	}
}

func TestResolveBrazilianNumberMatchesQueryAndNormalizesAD(t *testing.T) {
	brNumberCache.Flush()
	lid12 := types.NewJID("200000000000012", types.HiddenUserServer)
	lid13AD := types.JID{User: "200000000000013", Device: 7, Server: types.HiddenUserServer}
	want13 := lid13AD.ToNonAD()

	queryOnly := func(_ context.Context, _ []string) ([]types.IsOnWhatsAppResponse, error) {
		return []types.IsOnWhatsAppResponse{
			{Query: "+551187654321", JID: lid12, IsIn: true},
			{Query: "+5511987654321", JID: lid13AD, IsIn: true},
		}, nil
	}

	got := resolveBrazilianNumber(context.Background(), queryOnly, types.NewJID("5511987654321", types.DefaultUserServer))
	if got != want13 {
		t.Fatalf("got %s, want %s", got, want13)
	}
}

func TestResolveBrazilianNumberCoalescesConcurrentLookups(t *testing.T) {
	brNumberCache.Flush()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	accountLID := types.NewJID("300000000000001", types.HiddenUserServer)

	slowCheck := func(_ context.Context, q []string) ([]types.IsOnWhatsAppResponse, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return []types.IsOnWhatsAppResponse{{Query: "+551187654321", JID: accountLID, IsIn: true}}, nil
	}

	const workers = 6
	results := make([]types.JID, workers)
	var wg sync.WaitGroup
	inputs := []types.JID{
		types.NewJID("5511987654321", types.DefaultUserServer),
		types.NewJID("551187654321", types.DefaultUserServer),
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0] = resolveBrazilianNumber(context.Background(), slowCheck, inputs[0])
	}()
	<-started

	for i := 1; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = resolveBrazilianNumber(context.Background(), slowCheck, inputs[i%2])
		}()
	}
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected concurrent lookups to coalesce into 1 call, got %d", got)
	}
	for i, got := range results {
		if got != accountLID {
			t.Fatalf("worker %d got %s, want %s", i, got, accountLID)
		}
	}
}

func TestResolveBrazilianNumberDoesNotCacheEmptyResponse(t *testing.T) {
	brNumberCache.Flush()
	in := types.NewJID("5511977776666", types.DefaultUserServer)
	want := types.NewJID("551177776666", types.DefaultUserServer)

	empty := func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) { return nil, nil }
	if got := resolveBrazilianNumber(context.Background(), empty, in); got != in {
		t.Fatalf("empty response got %s, want %s", got, in)
	}

	found := func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) {
		return []types.IsOnWhatsAppResponse{{Query: "+551177776666", JID: want, IsIn: true}}, nil
	}
	if got := resolveBrazilianNumber(context.Background(), found, in); got != want {
		t.Fatalf("subsequent lookup after empty response was negatively cached: got %s, want %s", got, want)
	}
}

type stubLIDStore struct {
	pnByLID map[types.JID]types.JID
	lidByPN map[types.JID]types.JID
}

func (s *stubLIDStore) PutManyLIDMappings(context.Context, []store.LIDMapping) error { return nil }
func (s *stubLIDStore) PutLIDMapping(context.Context, types.JID, types.JID) error    { return nil }
func (s *stubLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return s.pnByLID[lid.ToNonAD()], nil
}
func (s *stubLIDStore) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	return s.lidByPN[pn.ToNonAD()], nil
}
func (s *stubLIDStore) GetManyLIDsForPNs(_ context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	out := make(map[types.JID]types.JID, len(pns))
	for _, pn := range pns {
		if lid, ok := s.lidByPN[pn.ToNonAD()]; ok {
			out[pn] = lid
		}
	}
	return out, nil
}

func TestPublishSentMessageEventPopulatesRecipientAltForLID(t *testing.T) {
	t.Setenv("WEBHOOK_FORMAT", "json")
	s := makeTestServer(t)

	eventsCh := make(chan map[string]interface{}, 2)
	origPub := publishEventToRabbit
	publishEventToRabbit = func(data []byte, token, userID string, queue ...string) {
		var event map[string]interface{}
		if err := json.Unmarshal(data, &event); err == nil {
			eventsCh <- event
		}
	}
	t.Cleanup(func() { publishEventToRabbit = origPub })

	const userID, token = "lid-recipient-alt-user", "lid-recipient-alt-token"
	ownerPN := types.NewJID("5511900000001", types.DefaultUserServer)
	ownerLID := types.NewJID("111111111111111", types.HiddenUserServer)
	recipPN := types.NewJID("5511987654321", types.DefaultUserServer)
	recipLID := types.NewJID("222222222222222", types.HiddenUserServer)

	lids := &stubLIDStore{
		pnByLID: map[types.JID]types.JID{recipLID: recipPN, ownerLID: ownerPN},
		lidByPN: map[types.JID]types.JID{recipPN: recipLID, ownerPN: ownerLID},
	}
	client := whatsmeow.NewClient(&store.Device{ID: &ownerPN, LIDs: lids}, nil)
	mycli := &MyClient{WAClient: client, userID: userID, token: token, db: s.db, s: s}
	userinfocache.SetDefault(token, Values{m: map[string]string{
		"Id": userID, "Token": token, "Name": "Test", "Events": "All", "Webhook": "",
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

	s.publishSentMessageEvent(token, userID, userID, recipLID, recipPN.User, "lid-msg-1",
		&waE2E.Message{Conversation: proto.String("hi")}, time.Unix(1700000000, 0))

	select {
	case ev := <-eventsCh:
		info := ev["event"].(map[string]interface{})["Info"].(map[string]interface{})
		if info["RecipientAlt"] != recipPN.String() {
			t.Fatalf("RecipientAlt = %v, want %s", info["RecipientAlt"], recipPN.String())
		}
		if info["SenderAlt"] != ownerLID.String() {
			t.Fatalf("SenderAlt = %v, want %s", info["SenderAlt"], ownerLID.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sent message event")
	}
	// The same shared store can contain a number learned by another device.
	// An explicit LID must not expose it in the synthetic send event.
	s.publishSentMessageEvent(token, userID, userID, recipLID, recipLID.String(), "lid-msg-2",
		&waE2E.Message{Conversation: proto.String("hi")}, time.Unix(1700000001, 0))
	select {
	case ev := <-eventsCh:
		info := ev["event"].(map[string]interface{})["Info"].(map[string]interface{})
		if info["Chat"] != recipLID.String() || (info["RecipientAlt"] != nil && info["RecipientAlt"] != "") {
			t.Fatalf("unexpected LID event: %v", info)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LID event")
	}
}

func TestDeleteAndReactValidateAndResolveRecipientFields(t *testing.T) {
	const userID = "delete-react-resolve-user"
	owner := types.NewJID("5511900000001", types.DefaultUserServer)
	ambiguous := "5511999999999"
	lids := &stubLIDStore{
		pnByLID: map[types.JID]types.JID{
			types.NewJID(ambiguous, types.HiddenUserServer): types.NewJID("5511111111111", types.DefaultUserServer),
		},
		lidByPN: map[types.JID]types.JID{
			types.NewJID(ambiguous, types.DefaultUserServer): types.NewJID("999999999999999", types.HiddenUserServer),
		},
	}
	client := whatsmeow.NewClient(&store.Device{ID: &owner, LIDs: lids}, nil)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	s := &server{}
	for _, tc := range []struct {
		name    string
		path    string
		body    string
		handler http.HandlerFunc
	}{
		{
			name:    "delete-ambiguous-bare-id",
			path:    "/chat/delete",
			body:    `{"Phone":"5511999999999","Id":"msg-1"}`,
			handler: s.DeleteMessage(),
		},
		{
			name:    "delete-invalid-bare-username",
			path:    "/chat/delete",
			body:    `{"Phone":"not-a-phone","Id":"msg-1"}`,
			handler: s.DeleteMessage(),
		},
		{
			name:    "react-ambiguous-bare-id",
			path:    "/chat/react",
			body:    `{"Phone":"5511999999999","Body":"👍","Id":"msg-1"}`,
			handler: s.React(),
		},
		{
			name:    "react-invalid-bare-username",
			path:    "/chat/react",
			body:    `{"Phone":"not-a-phone","Body":"👍","Id":"msg-1"}`,
			handler: s.React(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s status = %d, want 400 (%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestResolveBrazilianNumberAmbiguousAccounts(t *testing.T) {
	short := types.NewJID("551187654321", types.DefaultUserServer)
	long := types.NewJID("5511987654321", types.DefaultUserServer)
	a := types.NewJID("100000000000012", types.HiddenUserServer)
	b := types.NewJID("100000000000013", types.HiddenUserServer)
	for _, tc := range []struct {
		name      string
		requested types.JID
		replies   []types.IsOnWhatsAppResponse
	}{
		{"only short identified", long, []types.IsOnWhatsAppResponse{
			{JID: a, PhoneNumber: short, IsIn: true}, {JID: b, IsIn: true},
		}},
		{"only long identified", short, []types.IsOnWhatsAppResponse{
			{JID: a, IsIn: true}, {JID: b, Query: "+" + long.User, IsIn: true},
		}},
		{"neither identified", long, []types.IsOnWhatsAppResponse{
			{JID: b, IsIn: true}, {JID: a, IsIn: true},
		}},
		{"conflicting matches", short, []types.IsOnWhatsAppResponse{
			{JID: a, PhoneNumber: short, IsIn: true}, {JID: b, Query: short.User, IsIn: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			brNumberCache.Flush()
			t.Cleanup(brNumberCache.Flush)
			check := func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) { return tc.replies, nil }
			if got := resolveBrazilianNumber(context.Background(), check, tc.requested); got != tc.requested {
				t.Errorf("ambiguous result resolved to %s, want original %s", got, tc.requested)
			}
			if _, ok := brNumberCache.Get(tc.requested.User); ok {
				t.Error("ambiguous variant was cached")
			}
			// A subsequent unambiguous response must be usable immediately.
			check = func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) {
				return []types.IsOnWhatsAppResponse{{JID: a, PhoneNumber: short, IsIn: true}, {JID: b, PhoneNumber: long, IsIn: true}}, nil
			}
			want := a
			if tc.requested == long {
				want = b
			}
			if got := resolveBrazilianNumber(context.Background(), check, tc.requested); got != want {
				t.Errorf("retry resolved to %s, want %s", got, want)
			}
		})
	}
}
