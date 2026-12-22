package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/rs/zerolog/log"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// WhatsApp only hides a message in a chat with a disappearing-message timer
// when the sender stamps the timer on it: ContextInfo.Expiration is the timer
// length and ContextInfo.EphemeralSettingTimestamp names the moment the timer
// was switched on. Clients ignore Expiration without the timestamp.
//
// With WUZAPI_RESPECT_DISAPPEARING_MESSAGES=true, WuzAPI learns each chat's
// timer per account (user id, linked WhatsApp account and chat) from what WhatsApp tells it, keeps it in
// the database, and stamps it on supported outgoing messages. A chat nothing is
// known about is left alone: there is no default timer. With the variable unset
// nothing is learnt, stored or stamped.
//
// Learning sources: group info events, history sync conversations, ephemeral
// setting protocol messages and the ContextInfo of messages seen in the chat,
// including the account's own messages sent from another device.

// disappearingMessagesEnabled is opt-in so existing installations keep sending
// messages exactly as before.
func disappearingMessagesEnabled() bool {
	return os.Getenv("WUZAPI_RESPECT_DISAPPEARING_MESSAGES") == "true"
}

// accountOwner is implemented by a sender that knows which linked WhatsApp
// account it sends as.
type accountOwner interface{ ownAccountJID() string }

// ownAccountJID is the linked account's own user JID, without a device part
// (the form stored in users.jid), or "" when the client is not paired.
func ownAccountJID(client any) string {
	switch c := client.(type) {
	case accountOwner:
		return c.ownAccountJID()
	case *whatsmeow.Client:
		if c != nil && c.Store != nil {
			if id := c.Store.GetJID(); !id.IsEmpty() {
				return id.ToNonAD().String()
			}
		}
	}
	return ""
}

// disappearing is nil unless the feature is enabled (set in main).
var disappearing *disappearingStore

// disappearingSetting is the last known timer of one chat. expiration 0 is a
// recorded "disabled": it stays in the table so an older setting cannot switch
// the timer back on.
type disappearingSetting struct {
	expiration uint32
	setAt      int64
}

type disappearingStore struct {
	db *sqlx.DB
}

func newDisappearingStore(db *sqlx.DB) *disappearingStore {
	return &disappearingStore{db: db}
}

// chatAliases returns the other known forms of a direct chat: the phone-number
// JID of a LID and the LID of a phone-number JID. It is nil when no mapping is
// available, and returns nothing for a form it cannot map.
type chatAliases func(types.JID) []types.JID

// get reads one stored row, or nil. The database is the only state: several
// processes may share it, and an update another process made must be seen.
func (s *disappearingStore) get(userID, account, chat string) (*disappearingSetting, error) {
	var row struct {
		Expiration int64 `db:"expiration"`
		SetAt      int64 `db:"setting_timestamp"`
	}
	err := s.db.Get(&row, s.db.Rebind(
		"SELECT expiration, setting_timestamp FROM disappearing_chats WHERE user_id = ? AND account_jid = ? AND chat_jid = ?"),
		userID, account, chat)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &disappearingSetting{expiration: uint32(row.Expiration), setAt: row.SetAt}, nil
}

// lookup returns the timer to stamp for a chat, if it is known to be enabled.
// A direct chat can have been learnt under its LID before the LID could be
// mapped to a phone number (or the reverse), so every known form of the chat is
// read and the newest setting wins; on an equal time a disable wins.
func (s *disappearingStore) lookup(userID, account string, chat types.JID, aliases chatAliases) (disappearingSetting, bool) {
	if account == "" || !disappearingChatSupported(chat) {
		return disappearingSetting{}, false
	}
	forms := []types.JID{chat.ToNonAD()}
	if aliases != nil && chat.Server != types.GroupServer {
		for _, a := range aliases(chat.ToNonAD()) {
			if disappearingChatSupported(a) {
				forms = append(forms, a.ToNonAD())
			}
		}
	}
	var best *disappearingSetting
	for _, f := range forms {
		v, err := s.get(userID, account, f.String())
		if err != nil {
			log.Warn().Err(err).Msg("disappearing: could not read a chat timer")
			return disappearingSetting{}, false
		}
		if v != nil && (best == nil || v.setAt > best.setAt ||
			(v.setAt == best.setAt && v.expiration == 0 && best.expiration != 0)) {
			best = v
		}
	}
	if best == nil || best.expiration == 0 || best.setAt <= 0 {
		return disappearingSetting{}, false
	}
	return *best, true
}

// learn records a chat's timer under the key from disappearingChatKey. setAt
// is when the setting was made, in Unix seconds, and must be known: a setting
// without a time cannot be ordered against the stored one, so it is ignored.
// A strictly newer setting replaces the stored one, so a stale history sync or
// message cannot undo a later change or re-enable a disabled timer. Times are
// whole seconds, so on an equal time a disable (expiration 0) wins over an
// enable and an enable never overrides an equal-time disable.
//
// Rows belong to a linked WhatsApp account (account is its own user JID,
// captured when the event arrived), not only to the WuzAPI user, whose id stays
// the same when a different number is paired. A late batch from an old account
// therefore writes under the old account, which is never read for the new one,
// and is not written at all once users.jid names another account.
//
// The rule lives in the SQL predicate, so it also holds between processes
// sharing one database. The row is written only while the user still exists:
// background history learning can finish after the user was deleted.
func (s *disappearingStore) learn(userID, account, chat string, expiration uint32, setAt int64) bool {
	if userID == "" || account == "" || chat == "" || setAt <= 0 || expiration > math.MaxInt32 {
		return false
	}
	res, err := s.db.Exec(s.db.Rebind(`INSERT INTO disappearing_chats (user_id, account_jid, chat_jid, expiration, setting_timestamp)
SELECT u.id, u.jid, CAST(? AS TEXT), CAST(? AS INTEGER), CAST(? AS BIGINT)
FROM users u
WHERE u.id = ? AND u.jid = ?
ON CONFLICT (user_id, account_jid, chat_jid) DO UPDATE SET
    expiration = excluded.expiration,
    setting_timestamp = excluded.setting_timestamp,
    updated_at = CURRENT_TIMESTAMP
WHERE excluded.setting_timestamp > disappearing_chats.setting_timestamp
   OR (excluded.setting_timestamp = disappearing_chats.setting_timestamp
       AND excluded.expiration = 0 AND disappearing_chats.expiration <> 0)`),
		chat, int64(expiration), setAt, userID, account)
	if err != nil {
		log.Warn().Err(err).Msg("disappearing: could not store a chat timer")
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

// clearDisappearingChats forgets every timer of a user. A new pairing or a
// logout ends the linked account the timers were learnt from.
func clearDisappearingChats(db *sqlx.DB, userID string) {
	if _, err := db.Exec(db.Rebind("DELETE FROM disappearing_chats WHERE user_id = ?"), userID); err != nil {
		log.Warn().Err(err).Str("user_id", userID).Msg("disappearing: could not clear chat timers")
	}
}

// disappearingChatSupported is true for chats that can have a timer. Channels,
// status and broadcast lists cannot.
func disappearingChatSupported(chat types.JID) bool {
	switch chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
		return !chat.IsEmpty()
	}
	return false
}

// disappearingChatKey is the key a chat is written under. A direct chat can
// arrive as a LID and be addressed by phone number (or the reverse); when the
// LID maps to a phone number the phone-number form is used, so both land on one
// row. A LID that cannot be mapped keeps its own key (lookup reads both forms).
func disappearingChatKey(chat types.JID, aliases chatAliases) (string, bool) {
	if !disappearingChatSupported(chat) {
		return "", false
	}
	chat = chat.ToNonAD()
	if chat.Server == types.HiddenUserServer && aliases != nil {
		for _, a := range aliases(chat) {
			if a.Server == types.DefaultUserServer && !a.IsEmpty() {
				chat = a.ToNonAD()
				break
			}
		}
	}
	return chat.String(), true
}

// lidAliasesFor maps a chat to its other form through the client's store.
func lidAliasesFor(client *whatsmeow.Client) chatAliases {
	if client == nil || client.Store == nil {
		return nil
	}
	return lidAliasesForStore(client.Store.LIDs)
}

func lidAliasesForStore(lids store.LIDStore) chatAliases {
	if lids == nil {
		return nil
	}
	return func(j types.JID) []types.JID {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var other types.JID
		var err error
		switch j.Server {
		case types.HiddenUserServer:
			other, err = lids.GetPNForLID(ctx, j)
		case types.DefaultUserServer:
			other, err = lids.GetLIDForPN(ctx, j)
		default:
			return nil
		}
		if err != nil || other.IsEmpty() {
			return nil
		}
		return []types.JID{other}
	}
}

// learnFromMessage reads the timer out of a message seen in a chat. Two kinds
// of message carry it. An ephemeral setting protocol message is the setting
// itself. Any other message from a member carries the chat's current timer in
// its ContextInfo, with the time the timer was set.
//
// A ContextInfo without Expiration is NOT proof the timer is off: reactions,
// receipts and messages from old clients carry none. It disables a timer only
// when it names a setting time newer than the stored one; without a setting
// time it is ignored. Likewise a timer without a setting time is ignored.
func (s *disappearingStore) learnFromMessage(userID, account string, chat types.JID, aliases chatAliases, msg *waE2E.Message, seen time.Time) {
	if msg == nil {
		return
	}
	var expiration uint32
	var setAt int64
	if pm := msg.GetProtocolMessage(); pm != nil {
		if pm.GetType() != waE2E.ProtocolMessage_EPHEMERAL_SETTING {
			return
		}
		expiration = pm.GetEphemeralExpiration()
		setAt = pm.GetEphemeralSettingTimestamp()
		if setAt == 0 && !seen.IsZero() {
			setAt = seen.Unix()
		}
	} else if ci := contextInfoOf(msg); ci != nil && ci.GetEphemeralSettingTimestamp() != 0 {
		expiration = ci.GetExpiration()
		setAt = ci.GetEphemeralSettingTimestamp()
	} else {
		// No timer information: skip before the chat key is built, which can
		// cost a LID store lookup for every message the account receives.
		return
	}
	if key, ok := disappearingChatKey(chat, aliases); ok {
		s.learn(userID, account, key, expiration, setAt)
	}
}

// learnFromGroupInfo reads a group's timer change. The event carries no
// setting time of its own, so the time of the event stands in for it.
func (s *disappearingStore) learnFromGroupInfo(userID, account string, evt *events.GroupInfo) {
	if evt == nil || evt.Ephemeral == nil {
		return
	}
	key, ok := disappearingChatKey(evt.JID, nil)
	if !ok {
		return
	}
	var exp uint32
	if evt.Ephemeral.IsEphemeral {
		exp = evt.Ephemeral.DisappearingTimer
	}
	s.learn(userID, account, key, exp, evt.Timestamp.Unix())
}

// learnFromHistorySync reads each conversation's timer.
func (s *disappearingStore) learnFromHistorySync(userID, account string, aliases chatAliases, data *waHistorySync.HistorySync) {
	for _, conv := range data.GetConversations() {
		if conv == nil || conv.GetID() == "" {
			continue
		}
		chat, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		key, ok := disappearingChatKey(chat, aliases)
		if !ok {
			continue
		}
		s.learn(userID, account, key, conv.GetEphemeralExpiration(), conv.GetEphemeralSettingTimestamp())
	}
}

// applyDisappearing stamps the chat's known timer on an outgoing message.
// Fields the caller already set (a quote, mentions, an explicit timer) are kept.
func applyDisappearing(userID string, client any, to types.JID, m *waE2E.Message) {
	s := disappearing
	if s == nil || m == nil {
		return
	}
	var aliases chatAliases
	if c, ok := client.(*whatsmeow.Client); ok {
		aliases = lidAliasesFor(c)
	}
	setting, ok := s.lookup(userID, ownAccountJID(client), to, aliases)
	if !ok {
		return
	}
	// A plain conversation string has no ContextInfo; WhatsApp clients send
	// the same text as an extended text message when it needs one.
	if m.Conversation != nil && m.ExtendedTextMessage == nil {
		m.ExtendedTextMessage = &waE2E.ExtendedTextMessage{Text: m.Conversation}
		m.Conversation = nil
	}
	forEachContextInfo(m, func(ci *waE2E.ContextInfo) *waE2E.ContextInfo {
		if ci == nil {
			ci = &waE2E.ContextInfo{}
		}
		if ci.Expiration == nil {
			ci.Expiration = proto.Uint32(setting.expiration)
		}
		if ci.EphemeralSettingTimestamp == nil {
			ci.EphemeralSettingTimestamp = proto.Int64(setting.setAt)
		}
		return ci
	})
}

func contextInfoOf(m *waE2E.Message) *waE2E.ContextInfo {
	var found *waE2E.ContextInfo
	forEachContextInfo(m, func(ci *waE2E.ContextInfo) *waE2E.ContextInfo {
		if found == nil && ci != nil {
			found = ci
		}
		return ci
	})
	return found
}

// forEachContextInfo visits the ContextInfo slot of every message type that
// has one and is present, and walks the wrappers that hold a user message.
// Reactions, protocol messages (edits, revokes), polls votes and the like have
// no slot and are never visited. f returns the value to store back.
func forEachContextInfo(m *waE2E.Message, f func(*waE2E.ContextInfo) *waE2E.ContextInfo) {
	if m == nil {
		return
	}
	if x := m.ExtendedTextMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.ImageMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.VideoMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.AudioMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.DocumentMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.StickerMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.PollCreationMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.ContactMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.ContactsArrayMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.LocationMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.LiveLocationMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.ButtonsMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.ListMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.InteractiveMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	if x := m.TemplateMessage; x != nil {
		x.ContextInfo = f(x.ContextInfo)
	}
	// BuildPollCreation fills V3 (or V2 for a single-choice poll in older
	// clients), so every poll slot that has a ContextInfo is visited.
	for _, x := range []*waE2E.PollCreationMessage{
		m.PollCreationMessageV2, m.PollCreationMessageV3,
		m.PollCreationMessageV5, m.PollCreationMessageV6,
	} {
		if x != nil {
			x.ContextInfo = f(x.ContextInfo)
		}
	}
	for _, w := range []*waE2E.FutureProofMessage{
		m.DocumentWithCaptionMessage, m.ViewOnceMessage, m.ViewOnceMessageV2,
		m.PollCreationMessageV4,
	} {
		if w != nil {
			forEachContextInfo(w.Message, f)
		}
	}
}

// recordGroupTimer notes a group timer this account has just set through the
// API, so sends into the group follow it without waiting for WhatsApp to echo
// the change. expiration 0 records "disabled".
func recordGroupTimer(userID string, client any, group types.JID, expiration time.Duration, at time.Time) {
	if disappearing == nil || group.Server != types.GroupServer {
		return
	}
	disappearing.learn(userID, ownAccountJID(client), group.ToNonAD().String(), uint32(expiration/time.Second), at.Unix())
}
