package main

import (
	"context"
	"os"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// contactStoreSkipped is opt-in so existing installations keep storing contacts
// and chat settings unless they explicitly request data minimization.
func contactStoreSkipped() bool {
	return *skipContacts || os.Getenv("WUZAPI_SKIP_CONTACTS") == "true"
}

// applyContactPrivacy stops whatsmeow from persisting the linked account's
// address book (saved names, push names, business names and redacted phones)
// and per-chat settings (muted, pinned, archived) received through app state
// and history sync. Sending and receiving messages do not depend on them.
// The WASA root secret is still delegated to the original store because it is
// protocol state, not user data.
//
// It must run again on PairSuccess: the first save of a newly paired device
// replaces every store with the SQL store, and app state sync starts on the
// reconnect that follows.
func applyContactPrivacy(device *store.Device, skip bool) {
	if !skip || device == nil {
		return
	}
	device.Contacts = discardContactStore{}
	if device.ChatSettings != nil {
		device.ChatSettings = discardChatSettingsStore{ChatSettingsStore: device.ChatSettings}
	}
}

type discardContactStore struct{}

var _ store.ContactStore = discardContactStore{}

func (discardContactStore) PutPushName(context.Context, types.JID, string) (bool, string, error) {
	return false, "", nil
}

func (discardContactStore) PutBusinessName(context.Context, types.JID, string) (bool, string, error) {
	return false, "", nil
}

func (discardContactStore) PutContactName(context.Context, types.JID, string, string) error {
	return nil
}

func (discardContactStore) PutAllContactNames(context.Context, []store.ContactEntry) error {
	return nil
}

func (discardContactStore) PutManyRedactedPhones(context.Context, []store.RedactedPhoneEntry) error {
	return nil
}

func (discardContactStore) GetContact(context.Context, types.JID) (types.ContactInfo, error) {
	return types.ContactInfo{}, nil
}

func (discardContactStore) GetAllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	return map[types.JID]types.ContactInfo{}, nil
}

type discardChatSettingsStore struct {
	store.ChatSettingsStore
}

func (discardChatSettingsStore) PutMutedUntil(context.Context, types.JID, time.Time) error {
	return nil
}

func (discardChatSettingsStore) PutPinned(context.Context, types.JID, bool) error {
	return nil
}

func (discardChatSettingsStore) PutArchived(context.Context, types.JID, bool) error {
	return nil
}

func (discardChatSettingsStore) GetChatSettings(context.Context, types.JID) (types.LocalChatSettings, error) {
	return types.LocalChatSettings{}, nil
}
