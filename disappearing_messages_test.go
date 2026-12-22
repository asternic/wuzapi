package main

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	acctA     = "111111111@s.whatsapp.net"
	acctB     = "222222222@s.whatsapp.net"
	dmChat    = "123456789@s.whatsapp.net"
	dmChatLID = "987654321@lid"
	grpChat   = "120363000000000000@g.us"
)

func disappearingTestDB(t *testing.T, path string) *sqlx.DB {
	t.Helper()
	db, err := sqlx.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err := initializeSchema(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// testAccount is a sender that knows its account, for applyDisappearing.
type testAccount string

func (a testAccount) ownAccountJID() string { return string(a) }

type accountClient struct {
	*recoveryTestClient
	account string
}

func (c *accountClient) ownAccountJID() string { return c.account }

func addTestUsers(t *testing.T, db *sqlx.DB, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := db.Exec(db.Rebind(`INSERT INTO users (id, name, token, jid) VALUES (?, ?, ?, ?)`), id, id, "tok-"+id, acctA); err != nil {
			t.Fatal(err)
		}
	}
}

func disappearingTestStore(t *testing.T) *disappearingStore {
	t.Helper()
	db := disappearingTestDB(t, filepath.Join(t.TempDir(), "d.db"))
	addTestUsers(t, db, "u1", "u2", "userA", "userB", t.Name())
	s := newDisappearingStore(db)
	disappearing = s
	t.Cleanup(func() { disappearing = nil })
	return s
}

func jid(t *testing.T, s string) types.JID {
	t.Helper()
	j, err := types.ParseJID(s)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func textMsg(ci *waE2E.ContextInfo) *waE2E.Message {
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("hi"), ContextInfo: ci}}
}

func stampedOf(m *waE2E.Message) (uint32, int64, bool) {
	ci := m.GetExtendedTextMessage().GetContextInfo()
	return ci.GetExpiration(), ci.GetEphemeralSettingTimestamp(), ci != nil && ci.Expiration != nil
}

func TestDisappearingFlagOffLeavesMessagesAlone(t *testing.T) {
	t.Setenv("WUZAPI_RESPECT_DISAPPEARING_MESSAGES", "")
	if disappearingMessagesEnabled() {
		t.Fatal("must be off by default")
	}
	disappearing = nil
	m := textMsg(nil)
	applyDisappearing("u1", testAccount(acctA), jid(t, grpChat), m)
	if m.GetExtendedTextMessage().ContextInfo != nil {
		t.Fatal("message changed with the flag off")
	}
	// Learning is a no-op on a nil store's caller path: the hooks check the
	// variable, so nothing can be written.
	t.Setenv("WUZAPI_RESPECT_DISAPPEARING_MESSAGES", "true")
	if !disappearingMessagesEnabled() {
		t.Fatal("true must enable")
	}
}

func TestDisappearingUnknownChatUntouched(t *testing.T) {
	disappearingTestStore(t)
	m := textMsg(nil)
	applyDisappearing("u1", testAccount(acctA), jid(t, grpChat), m)
	if m.GetExtendedTextMessage().ContextInfo != nil {
		t.Fatal("an unknown chat must get no timer")
	}
}

func TestDisappearingLearnsFromEachSource(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name  string
		learn func(s *disappearingStore)
		chat  string
	}{
		{"group info", func(s *disappearingStore) {
			s.learnFromGroupInfo("u1", acctA, &events.GroupInfo{JID: jid(t, grpChat), Timestamp: now,
				Ephemeral: &types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 604800}})
		}, grpChat},
		{"history sync", func(s *disappearingStore) {
			s.learnFromHistorySync("u1", acctA, nil, &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{
				ID: proto.String(grpChat), EphemeralExpiration: proto.Uint32(604800), EphemeralSettingTimestamp: proto.Int64(now.Unix()),
			}}})
		}, grpChat},
		{"protocol message", func(s *disappearingStore) {
			s.learnFromMessage("u1", acctA, jid(t, grpChat), nil, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
				Type:                      waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(),
				EphemeralExpiration:       proto.Uint32(604800),
				EphemeralSettingTimestamp: proto.Int64(now.Unix()),
			}}, now)
		}, grpChat},
		{"message context", func(s *disappearingStore) {
			s.learnFromMessage("u1", acctA, jid(t, dmChat), nil, textMsg(&waE2E.ContextInfo{
				Expiration: proto.Uint32(604800), EphemeralSettingTimestamp: proto.Int64(now.Unix()),
			}), now)
		}, dmChat},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := disappearingTestStore(t)
			c.learn(s)
			m := textMsg(nil)
			applyDisappearing("u1", testAccount(acctA), jid(t, c.chat), m)
			exp, at, ok := stampedOf(m)
			if !ok || exp != 604800 || at != now.Unix() {
				t.Fatalf("stamped exp=%d at=%d ok=%v", exp, at, ok)
			}
		})
	}
}

func TestDisappearingProtocolMessageWithoutTimeUsesArrivalTime(t *testing.T) {
	s := disappearingTestStore(t)
	seen := time.Unix(1_800_000_500, 0)
	s.learnFromMessage("u1", acctA, jid(t, grpChat), nil, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(), EphemeralExpiration: proto.Uint32(86400),
	}}, seen)
	if v, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); !ok || v.setAt != seen.Unix() {
		t.Fatalf("got %+v ok=%v", v, ok)
	}
}

func TestDisappearingNewerWinsOlderIgnored(t *testing.T) {
	s := disappearingTestStore(t)
	chat := jid(t, grpChat)
	ctx := func(exp uint32, at int64) *waE2E.Message {
		return textMsg(&waE2E.ContextInfo{Expiration: proto.Uint32(exp), EphemeralSettingTimestamp: proto.Int64(at)})
	}
	s.learnFromMessage("u1", acctA, chat, nil, ctx(86400, 2000), time.Time{})
	s.learnFromMessage("u1", acctA, chat, nil, ctx(604800, 1000), time.Time{}) // older: ignored
	if v, _ := s.lookup("u1", acctA, jid(t, grpChat), nil); v.expiration != 86400 || v.setAt != 2000 {
		t.Fatalf("older setting overwrote: %+v", v)
	}
	s.learnFromMessage("u1", acctA, chat, nil, ctx(604800, 3000), time.Time{}) // newer: wins
	if v, _ := s.lookup("u1", acctA, jid(t, grpChat), nil); v.expiration != 604800 || v.setAt != 3000 {
		t.Fatalf("newer setting ignored: %+v", v)
	}
}

func TestDisappearingDisableStopsStampingAndStaysDisabled(t *testing.T) {
	s := disappearingTestStore(t)
	chat := jid(t, grpChat)
	enable := func(at int64) {
		s.learnFromGroupInfo("u1", acctA, &events.GroupInfo{JID: chat, Timestamp: time.Unix(at, 0),
			Ephemeral: &types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 86400}})
	}
	enable(1000)
	s.learnFromGroupInfo("u1", acctA, &events.GroupInfo{JID: chat, Timestamp: time.Unix(2000, 0),
		Ephemeral: &types.GroupEphemeral{IsEphemeral: false}})
	m := textMsg(nil)
	applyDisappearing("u1", testAccount(acctA), chat, m)
	if m.GetExtendedTextMessage().ContextInfo != nil {
		t.Fatal("a disabled chat was stamped")
	}
	// A stale history sync and a stale enable must not switch it back on.
	s.learnFromHistorySync("u1", acctA, nil, &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{
		ID: proto.String(grpChat), EphemeralExpiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1500),
	}}})
	enable(1200)
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); ok {
		t.Fatal("stale data re-enabled a disabled timer")
	}
	// A genuinely newer setting does.
	enable(3000)
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); !ok {
		t.Fatal("a newer enable was ignored")
	}
}

func TestDisappearingMessageWithoutTimerIsNotProofOfDisabling(t *testing.T) {
	s := disappearingTestStore(t)
	chat := jid(t, dmChat)
	s.learnFromMessage("u1", acctA, chat, nil, textMsg(&waE2E.ContextInfo{
		Expiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1000)}), time.Time{})
	// No ContextInfo, an empty one, and a zero timer with no setting time.
	s.learnFromMessage("u1", acctA, chat, nil, textMsg(nil), time.Unix(5000, 0))
	s.learnFromMessage("u1", acctA, chat, nil, textMsg(&waE2E.ContextInfo{}), time.Unix(5000, 0))
	s.learnFromMessage("u1", acctA, chat, nil, textMsg(&waE2E.ContextInfo{Expiration: proto.Uint32(0)}), time.Unix(5000, 0))
	s.learnFromMessage("u1", acctA, chat, nil, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("x")}}, time.Unix(5000, 0))
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), nil); !ok {
		t.Fatal("a message without a timer switched the timer off")
	}
	// Zero timer naming a newer setting time is an explicit disable.
	s.learnFromMessage("u1", acctA, chat, nil, textMsg(&waE2E.ContextInfo{
		Expiration: proto.Uint32(0), EphemeralSettingTimestamp: proto.Int64(2000)}), time.Time{})
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), nil); ok {
		t.Fatal("a newer zero timer did not disable")
	}
}

func TestDisappearingSettingWithoutTimeIsIgnored(t *testing.T) {
	s := disappearingTestStore(t)
	s.learnFromMessage("u1", acctA, jid(t, dmChat), nil, textMsg(&waE2E.ContextInfo{Expiration: proto.Uint32(86400)}), time.Unix(1000, 0))
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), nil); ok {
		t.Fatal("a timer with no setting time was learnt")
	}
}

func TestDisappearingAccountAndChatIsolation(t *testing.T) {
	s := disappearingTestStore(t)
	s.learn("userA", acctA, grpChat, 86400, 1000)
	m := textMsg(nil)
	applyDisappearing("userB", testAccount(acctA), jid(t, grpChat), m)
	if m.GetExtendedTextMessage().ContextInfo != nil {
		t.Fatal("user A's timer stamped user B's send")
	}
	m = textMsg(nil)
	applyDisappearing("userA", testAccount(acctA), jid(t, "120363000000000001@g.us"), m)
	if m.GetExtendedTextMessage().ContextInfo != nil {
		t.Fatal("one chat's timer stamped another chat")
	}
	m = textMsg(nil)
	applyDisappearing("userA", testAccount(acctA), jid(t, grpChat), m)
	if _, _, ok := stampedOf(m); !ok {
		t.Fatal("the owner's chat was not stamped")
	}
}

func TestDisappearingPreservesExistingContextInfo(t *testing.T) {
	s := disappearingTestStore(t)
	s.learn("u1", acctA, grpChat, 86400, 1000)
	m := textMsg(&waE2E.ContextInfo{
		StanzaID:     proto.String("QUOTED"),
		Participant:  proto.String(dmChat),
		MentionedJID: []string{dmChat},
	})
	applyDisappearing("u1", testAccount(acctA), jid(t, grpChat), m)
	ci := m.GetExtendedTextMessage().GetContextInfo()
	if ci.GetStanzaID() != "QUOTED" || ci.GetParticipant() != dmChat || len(ci.GetMentionedJID()) != 1 {
		t.Fatalf("existing fields lost: %+v", ci)
	}
	if ci.GetExpiration() != 86400 || ci.GetEphemeralSettingTimestamp() != 1000 {
		t.Fatalf("timer not stamped: %+v", ci)
	}
	// A timer the caller set explicitly is kept.
	m = textMsg(&waE2E.ContextInfo{Expiration: proto.Uint32(60), EphemeralSettingTimestamp: proto.Int64(7)})
	applyDisappearing("u1", testAccount(acctA), jid(t, grpChat), m)
	if exp, at, _ := stampedOf(m); exp != 60 || at != 7 {
		t.Fatalf("caller's timer replaced: %d %d", exp, at)
	}
}

func TestDisappearingSupportedAndUnsupportedTypes(t *testing.T) {
	s := disappearingTestStore(t)
	s.learn("u1", acctA, grpChat, 86400, 1000)
	chat := jid(t, grpChat)

	plain := &waE2E.Message{Conversation: proto.String("hi")}
	applyDisappearing("u1", testAccount(acctA), chat, plain)
	if plain.GetExtendedTextMessage().GetContextInfo().GetExpiration() != 86400 || plain.Conversation != nil {
		t.Fatalf("plain text not converted and stamped: %+v", plain)
	}
	for name, m := range map[string]*waE2E.Message{
		"image":    {ImageMessage: &waE2E.ImageMessage{}},
		"video":    {VideoMessage: &waE2E.VideoMessage{}},
		"audio":    {AudioMessage: &waE2E.AudioMessage{}},
		"document": {DocumentMessage: &waE2E.DocumentMessage{}},
		"sticker":  {StickerMessage: &waE2E.StickerMessage{}},
		"location": {LocationMessage: &waE2E.LocationMessage{}},
		"contact":  {ContactMessage: &waE2E.ContactMessage{}},
		"poll":     {PollCreationMessage: &waE2E.PollCreationMessage{}},
		"wrapped":  {DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{}}}},
	} {
		applyDisappearing("u1", testAccount(acctA), chat, m)
		if contextInfoOf(m).GetExpiration() != 86400 || contextInfoOf(m).GetEphemeralSettingTimestamp() != 1000 {
			t.Errorf("%s not stamped", name)
		}
	}
	untouched := map[string]*waE2E.Message{
		"reaction": {ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("x"), Key: &waCommon.MessageKey{ID: proto.String("A")}}},
		"revoke":   {ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum()}},
		"edit":     {EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("e")}}}},
		"pollvote": {PollUpdateMessage: &waE2E.PollUpdateMessage{}},
	}
	for name, m := range untouched {
		before := proto.Clone(m)
		applyDisappearing("u1", testAccount(acctA), chat, m)
		if !proto.Equal(before, m) {
			t.Errorf("%s was changed", name)
		}
	}
}

func TestDisappearingUnsupportedChatsNeverLearnOrStamp(t *testing.T) {
	s := disappearingTestStore(t)
	for _, j := range []string{"120363000000000000@newsletter", "status@broadcast", "123456789@broadcast"} {
		s.learnFromMessage("u1", acctA, jid(t, j), nil, textMsg(&waE2E.ContextInfo{
			Expiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1000)}), time.Time{})
		var n int
		if err := s.db.Get(&n, "SELECT COUNT(*) FROM disappearing_chats"); err != nil || n != 0 {
			t.Fatalf("%s: rows=%d err=%v", j, n, err)
		}
	}
}

func TestDisappearingLIDAndPhoneNumberShareARow(t *testing.T) {
	s := disappearingTestStore(t)
	resolve := func(j types.JID) []types.JID {
		switch j.String() {
		case dmChatLID:
			return []types.JID{jid(t, dmChat)}
		case dmChat:
			return []types.JID{jid(t, dmChatLID)}
		}
		return nil
	}
	s.learnFromMessage("u1", acctA, jid(t, dmChatLID), resolve, textMsg(&waE2E.ContextInfo{
		Expiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1000)}), time.Time{})
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), nil); !ok {
		t.Fatal("a LID message did not teach the phone-number chat")
	}
	key, _ := disappearingChatKey(jid(t, dmChat), resolve)
	if key != dmChat {
		t.Fatalf("key %q", key)
	}
}

func TestDisappearingPersistsAcrossStoreInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.db")
	firstDB := disappearingTestDB(t, path)
	addTestUsers(t, firstDB, "u1")
	first := newDisappearingStore(firstDB)
	first.learn("u1", acctA, grpChat, 86400, 1000)
	first.learn("u1", acctA, dmChat, 604800, 2000)
	first.learn("u1", acctA, dmChat, 0, 3000) // disabled

	second := newDisappearingStore(disappearingTestDB(t, path))
	if v, ok := second.lookup("u1", acctA, jid(t, grpChat), nil); !ok || v.expiration != 86400 || v.setAt != 1000 {
		t.Fatalf("not persisted: %+v ok=%v", v, ok)
	}
	if _, ok := second.lookup("u1", acctA, jid(t, dmChat), nil); ok {
		t.Fatal("a persisted disable was lost")
	}
	// The disable is remembered, so a stale enable after a restart is refused.
	if second.learn("u1", acctA, dmChat, 604800, 2500) {
		t.Fatal("stale enable accepted after restart")
	}
}

func TestDisappearingDeletedUserRowsAreRemoved(t *testing.T) {
	s := makeTestServer(t)
	disappearing = newDisappearingStore(s.db)
	t.Cleanup(func() { disappearing = nil })
	addTestUsers(t, s.db, "u1", "u2")
	disappearing.learn("u1", acctA, grpChat, 86400, 1000)
	disappearing.learn("u2", acctA, grpChat, 86400, 1000)
	if err := s.deleteUserAndHistory("u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := disappearing.lookup("u1", acctA, jid(t, grpChat), nil); ok {
		t.Fatal("deleted user's timer survived")
	}
	if _, ok := disappearing.lookup("u2", acctA, jid(t, grpChat), nil); !ok {
		t.Fatal("another user's timer was removed")
	}
}

func TestSendMessageWithRecoveryStampsKnownChat(t *testing.T) {
	s := disappearingTestStore(t)
	s.learn(t.Name(), acctA, grpChat, 86400, 1000)
	c := &accountClient{&recoveryTestClient{}, acctA}
	m := &waE2E.Message{Conversation: proto.String("hi")}
	if _, err := sendMessageWithRecovery(t.Name(), c, t.Context(), jid(t, grpChat), m); err != nil {
		t.Fatal(err)
	}
	if exp, at, ok := stampedOf(m); !ok || exp != 86400 || at != 1000 {
		t.Fatalf("send was not stamped: %d %d %v", exp, at, ok)
	}
}

func TestDisappearingPollCreationIsStamped(t *testing.T) {
	s := disappearingTestStore(t)
	s.learn(t.Name(), acctA, grpChat, 86400, 1000)
	client := &whatsmeow.Client{}
	// Whichever slot the pinned whatsmeow fills (today the original
	// PollCreationMessage; the V2-V6 slots are covered below), the message it
	// builds must come out of the real send path stamped.
	for _, selectable := range []int{0, 1} {
		m := client.BuildPollCreation("Q", []string{"A", "B"}, selectable)
		if contextInfoOf(m) != nil && contextInfoOf(m).Expiration != nil {
			t.Fatal("the built poll is already stamped")
		}
		c := &accountClient{&recoveryTestClient{}, acctA}
		if _, err := sendMessageWithRecovery(t.Name(), c, t.Context(), jid(t, grpChat), m); err != nil {
			t.Fatal(err)
		}
		ci := contextInfoOf(m)
		if ci.GetExpiration() != 86400 || ci.GetEphemeralSettingTimestamp() != 1000 {
			t.Fatalf("poll (selectable %d) not stamped: %+v", selectable, ci)
		}
	}
	for name, m := range map[string]*waE2E.Message{
		"v3": {PollCreationMessageV3: &waE2E.PollCreationMessage{}},
		"v2": {PollCreationMessageV2: &waE2E.PollCreationMessage{}},
		"v5": {PollCreationMessageV5: &waE2E.PollCreationMessage{}},
		"v6": {PollCreationMessageV6: &waE2E.PollCreationMessage{}},
		"v4": {PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{}}}},
	} {
		applyDisappearing(t.Name(), testAccount(acctA), jid(t, grpChat), m)
		if contextInfoOf(m).GetExpiration() != 86400 {
			t.Errorf("%s not stamped", name)
		}
	}
}

func TestDisappearingEqualSecondDisableWins(t *testing.T) {
	s := disappearingTestStore(t)
	if !s.learn("u1", acctA, grpChat, 86400, 1000) {
		t.Fatal("first enable refused")
	}
	if !s.learn("u1", acctA, grpChat, 0, 1000) {
		t.Fatal("an equal-time disable must replace an enable")
	}
	if s.learn("u1", acctA, grpChat, 86400, 1000) {
		t.Fatal("an enable must not override an equal-time disable")
	}
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); ok {
		t.Fatal("chat is stamped after a disable")
	}
	// Reverse arrival order lands in the same place.
	s.learn("u1", acctA, dmChat, 0, 2000)
	s.learn("u1", acctA, dmChat, 86400, 2000)
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), nil); ok {
		t.Fatal("disable then enable in one second ended enabled")
	}
	if s.learn("u1", acctA, dmChat, 604800, 2000) {
		t.Fatal("a second enable at the same time changed the row")
	}
}

func TestDisappearingNoCacheSeesOtherWriters(t *testing.T) {
	s := disappearingTestStore(t)
	other := newDisappearingStore(s.db) // a second process on the same database
	other.learn("u1", acctA, grpChat, 86400, 1000)
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); !ok {
		t.Fatal("a write by another store was not seen")
	}
	other.learn("u1", acctA, grpChat, 0, 2000)
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); ok {
		t.Fatal("a disable by another store was not seen")
	}
	// A rejected write reports false instead of pretending it happened.
	if s.learn("u1", acctA, grpChat, 86400, 1500) {
		t.Fatal("a rejected write reported success")
	}
}

func TestDisappearingLIDLearntBeforeMappingKnown(t *testing.T) {
	s := disappearingTestStore(t)
	// Learnt while the LID cannot be mapped: stored under the LID.
	s.learnFromMessage("u1", acctA, jid(t, dmChatLID), nil, textMsg(&waE2E.ContextInfo{
		Expiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1000)}), time.Time{})
	// The mapping appears later; a send addressed to the phone number or the LID
	// must still find it.
	aliases := func(j types.JID) []types.JID {
		switch j.String() {
		case dmChatLID:
			return []types.JID{jid(t, dmChat)}
		case dmChat:
			return []types.JID{jid(t, dmChatLID)}
		}
		return nil
	}
	for _, to := range []string{dmChat, dmChatLID} {
		if v, ok := s.lookup("u1", acctA, jid(t, to), aliases); !ok || v.setAt != 1000 {
			t.Fatalf("send to %s missed the stranded LID row", to)
		}
	}
	// New learning goes under the phone number; the newest of the two wins,
	// and a disable beats the older LID enable.
	s.learnFromMessage("u1", acctA, jid(t, dmChatLID), aliases, textMsg(&waE2E.ContextInfo{
		Expiration: proto.Uint32(0), EphemeralSettingTimestamp: proto.Int64(2000)}), time.Time{})
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), aliases); ok {
		t.Fatal("the newer disable under the phone number lost to the old LID row")
	}
}

func TestDisappearingClearedOnLogoutAndPairing(t *testing.T) {
	s := disappearingTestStore(t)
	s.learn("u1", acctA, grpChat, 86400, 1000)
	s.learn("u2", acctA, grpChat, 86400, 1000)
	clearDisappearingChats(s.db, "u1")
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); ok {
		t.Fatal("rows survived the clear")
	}
	if _, ok := s.lookup("u2", acctA, jid(t, grpChat), nil); !ok {
		t.Fatal("another user's rows were cleared")
	}
	// The stale setting of the old account cannot be re-learnt from old data
	// with an older time once cleared: a fresh row is simply stored.
	if !s.learn("u1", acctA, grpChat, 604800, 500) {
		t.Fatal("a cleared user could not learn again")
	}
}

func TestDisappearingNothingLearntForDeletedUser(t *testing.T) {
	s := disappearingTestStore(t)
	if s.learn("ghost", acctA, grpChat, 86400, 1000) {
		t.Fatal("a row was written for a user that does not exist")
	}
	var n int
	if err := s.db.Get(&n, "SELECT COUNT(*) FROM disappearing_chats WHERE user_id = 'ghost'"); err != nil || n != 0 {
		t.Fatalf("rows=%d err=%v", n, err)
	}
}

func TestDisappearingStaleHistorySyncAfterRepairingCannotTouchNewAccount(t *testing.T) {
	s := disappearingTestStore(t) // users.jid is account A
	data := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{
		ID: proto.String(grpChat), EphemeralExpiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1000),
	}}}
	// A sync from account A is still running (it captured account A when the
	// event arrived) while the user is re-paired to account B.
	repair := func() {
		clearDisappearingChats(s.db, "u1")
		if _, err := s.db.Exec(`UPDATE users SET jid = ? WHERE id = 'u1'`, acctB); err != nil {
			t.Fatal(err)
		}
	}
	repair()
	s.learnFromHistorySync("u1", acctA, nil, data) // the stale batch completes now
	var n int
	if err := s.db.Get(&n, "SELECT COUNT(*) FROM disappearing_chats WHERE user_id = 'u1'"); err != nil || n != 0 {
		t.Fatalf("stale sync wrote %d rows (err %v)", n, err)
	}
	m := textMsg(nil)
	applyDisappearing("u1", testAccount(acctB), jid(t, grpChat), m)
	if m.GetExtendedTextMessage().ContextInfo != nil {
		t.Fatal("a stale sync from account A stamped account B's send")
	}

	// Even a row that did get written under A (before users.jid changed) is
	// never read for B.
	if _, err := s.db.Exec(`UPDATE users SET jid = ? WHERE id = 'u1'`, acctA); err != nil {
		t.Fatal(err)
	}
	s.learnFromHistorySync("u1", acctA, nil, data)
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); !ok {
		t.Fatal("account A should have its own timer")
	}
	repair()
	if _, ok := s.lookup("u1", acctB, jid(t, grpChat), nil); ok {
		t.Fatal("account B read account A's timer")
	}
	// Account B learns normally.
	if !s.learn("u1", acctB, grpChat, 604800, 2000) {
		t.Fatal("the current account could not learn")
	}
	if v, ok := s.lookup("u1", acctB, jid(t, grpChat), nil); !ok || v.expiration != 604800 {
		t.Fatalf("B's own timer: %+v ok=%v", v, ok)
	}
}

func TestDisappearingRecordGroupTimerAfterSet(t *testing.T) {
	s := disappearingTestStore(t)
	at := time.Unix(1_800_000_000, 0)
	recordGroupTimer("u1", testAccount(acctA), jid(t, grpChat), 7*24*time.Hour, at)
	if v, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); !ok || v.expiration != 604800 || v.setAt != at.Unix() {
		t.Fatalf("set timer not recorded: %+v ok=%v", v, ok)
	}
	m := textMsg(nil)
	applyDisappearing("u1", testAccount(acctA), jid(t, grpChat), m)
	if exp, ts, ok := stampedOf(m); !ok || exp != 604800 || ts != at.Unix() {
		t.Fatalf("send after set not stamped: %d %d %v", exp, ts, ok)
	}
	recordGroupTimer("u1", testAccount(acctA), jid(t, grpChat), 0, at.Add(time.Minute)) // "off"
	if _, ok := s.lookup("u1", acctA, jid(t, grpChat), nil); ok {
		t.Fatal("timer still on after it was switched off")
	}
	// A direct chat is not a group: nothing is recorded.
	recordGroupTimer("u1", testAccount(acctA), jid(t, dmChat), time.Hour, at)
	if _, ok := s.lookup("u1", acctA, jid(t, dmChat), nil); ok {
		t.Fatal("a non-group was recorded")
	}
}

func TestDisappearingNoLIDLookupForMessagesWithoutTimerInfo(t *testing.T) {
	s := disappearingTestStore(t)
	lookups := 0
	aliases := func(types.JID) []types.JID { lookups++; return nil }
	lid := jid(t, dmChatLID)
	for name, m := range map[string]*waE2E.Message{
		"plain":       textMsg(nil),
		"empty ctx":   textMsg(&waE2E.ContextInfo{}),
		"expiry only": textMsg(&waE2E.ContextInfo{Expiration: proto.Uint32(86400)}),
		"reaction":    {ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("x")}},
		"revoke":      {ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum()}},
	} {
		s.learnFromMessage("u1", acctA, lid, aliases, m, time.Unix(5000, 0))
		if lookups != 0 {
			t.Fatalf("%s: %d LID lookups for a message with no timer information", name, lookups)
		}
	}
	// A message that does carry timer information resolves the chat.
	s.learnFromMessage("u1", acctA, lid, aliases, textMsg(&waE2E.ContextInfo{
		Expiration: proto.Uint32(86400), EphemeralSettingTimestamp: proto.Int64(1000)}), time.Time{})
	if lookups == 0 {
		t.Fatal("a message with a timer did not resolve the chat")
	}
}

func TestDisappearingStoreSQLiteAndPostgres(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		addTestUsers(t, db, "u1")
		s := newDisappearingStore(db)
		chat := jid(t, dmChat)

		if !s.learn("u1", acctA, chat.String(), 86400, 100) {
			t.Fatal("initial learn failed")
		}
		if v, ok := s.lookup("u1", acctA, chat, nil); !ok || v.expiration != 86400 || v.setAt != 100 {
			t.Fatalf("after initial learn: %+v ok=%v", v, ok)
		}

		// Newer timer replaces older.
		if !s.learn("u1", acctA, chat.String(), 604800, 200) {
			t.Fatal("newer learn failed")
		}
		if v, ok := s.lookup("u1", acctA, chat, nil); !ok || v.expiration != 604800 || v.setAt != 200 {
			t.Fatalf("after newer learn: %+v ok=%v", v, ok)
		}

		// Stale timer is ignored.
		if s.learn("u1", acctA, chat.String(), 86400, 150) {
			t.Fatal("stale learn should not overwrite")
		}

		// Equal-timestamp disable wins over enable.
		if !s.learn("u1", acctA, chat.String(), 0, 200) {
			t.Fatal("equal-timestamp disable failed")
		}
		if _, ok := s.lookup("u1", acctA, chat, nil); ok {
			t.Fatal("expected chat timer to be disabled")
		}
		// Equal-timestamp re-enable loses to disable.
		if s.learn("u1", acctA, chat.String(), 86400, 200) {
			t.Fatal("equal-timestamp enable should not override disable")
		}

		// Unknown user or mismatched account JID is not stored.
		if s.learn("missing", acctA, chat.String(), 86400, 300) {
			t.Fatal("missing user should not store timer")
		}
		if s.learn("u1", acctB, chat.String(), 86400, 300) {
			t.Fatal("mismatched users.jid should not store timer")
		}

		// Values beyond signed 32-bit INTEGER must be rejected safely instead of overflowing PostgreSQL int4.
		if s.learn("u1", acctA, chat.String(), uint32(math.MaxInt32)+1, 400) {
			t.Fatal("expiration > math.MaxInt32 should be rejected")
		}

		// Clear removes timers for the user.
		if !s.learn("u1", acctA, chat.String(), 86400, 500) {
			t.Fatal("re-enable with newer timestamp failed")
		}
		clearDisappearingChats(db, "u1")
		if _, ok := s.lookup("u1", acctA, chat, nil); ok {
			t.Fatal("clearDisappearingChats did not clear timer")
		}
	})
}
