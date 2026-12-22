package main

import (
	"context"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type recordingContactStore struct {
	discardContactStore
	writes int
}

func (r *recordingContactStore) PutContactName(context.Context, types.JID, string, string) error {
	r.writes++
	return nil
}

type recordingChatSettingsStore struct {
	writes     int
	secretSets int
}

func (r *recordingChatSettingsStore) PutMutedUntil(context.Context, types.JID, time.Time) error {
	r.writes++
	return nil
}

func (r *recordingChatSettingsStore) PutPinned(context.Context, types.JID, bool) error {
	r.writes++
	return nil
}

func (r *recordingChatSettingsStore) PutArchived(context.Context, types.JID, bool) error {
	r.writes++
	return nil
}

func (r *recordingChatSettingsStore) PutWASARootSecretID(context.Context, types.JID, types.MessageID) error {
	r.secretSets++
	return nil
}

func (r *recordingChatSettingsStore) GetWASARootSecretID(context.Context, types.JID) (types.MessageID, error) {
	return "", nil
}

func (r *recordingChatSettingsStore) GetChatSettings(context.Context, types.JID) (types.LocalChatSettings, error) {
	return types.LocalChatSettings{Found: true, Pinned: true}, nil
}

func TestContactStoreSkippedRequiresAnExplicitTrueValue(t *testing.T) {
	previous := *skipContacts
	t.Cleanup(func() { *skipContacts = previous })
	*skipContacts = false

	for _, value := range []string{"", "false", "TRUE", "1", " true "} {
		t.Setenv("WUZAPI_SKIP_CONTACTS", value)
		if contactStoreSkipped() {
			t.Fatalf("enabled contact store skipping for %q", value)
		}
	}
	t.Setenv("WUZAPI_SKIP_CONTACTS", "true")
	if !contactStoreSkipped() {
		t.Fatal("did not enable contact store skipping for true")
	}

	t.Setenv("WUZAPI_SKIP_CONTACTS", "")
	*skipContacts = true
	if !contactStoreSkipped() {
		t.Fatal("did not enable contact store skipping for the -skipcontacts flag")
	}
}

func TestApplyContactPrivacyKeepsStoresWhenDisabled(t *testing.T) {
	contacts := &recordingContactStore{}
	settings := &recordingChatSettingsStore{}
	device := &store.Device{Contacts: contacts, ChatSettings: settings}

	applyContactPrivacy(device, false)

	if device.Contacts != contacts || device.ChatSettings != settings {
		t.Fatal("replaced stores although contact privacy is disabled")
	}
}

func TestApplyContactPrivacyDiscardsContactsAndChatSettings(t *testing.T) {
	ctx := context.Background()
	jid := types.NewJID("5511999999999", types.DefaultUserServer)
	contacts := &recordingContactStore{}
	settings := &recordingChatSettingsStore{}
	device := &store.Device{Contacts: contacts, ChatSettings: settings}

	applyContactPrivacy(device, true)

	if err := device.Contacts.PutContactName(ctx, jid, "Full Name", "First"); err != nil {
		t.Fatal(err)
	}
	if err := device.Contacts.PutAllContactNames(ctx, []store.ContactEntry{{JID: jid, FullName: "Full Name"}}); err != nil {
		t.Fatal(err)
	}
	if changed, _, err := device.Contacts.PutPushName(ctx, jid, "Push"); err != nil || changed {
		t.Fatalf("push name reported changed=%v err=%v", changed, err)
	}
	if contacts.writes != 0 {
		t.Fatalf("contact store received %d writes", contacts.writes)
	}
	all, err := device.Contacts.GetAllContacts(ctx)
	if err != nil || len(all) != 0 {
		t.Fatalf("got %d contacts, err=%v", len(all), err)
	}
	if info, err := device.Contacts.GetContact(ctx, jid); err != nil || info.Found {
		t.Fatalf("got contact found=%v err=%v", info.Found, err)
	}

	if err := device.ChatSettings.PutPinned(ctx, jid, true); err != nil {
		t.Fatal(err)
	}
	if err := device.ChatSettings.PutArchived(ctx, jid, true); err != nil {
		t.Fatal(err)
	}
	if err := device.ChatSettings.PutMutedUntil(ctx, jid, store.MutedForever); err != nil {
		t.Fatal(err)
	}
	if settings.writes != 0 {
		t.Fatalf("chat settings store received %d writes", settings.writes)
	}
	if local, err := device.ChatSettings.GetChatSettings(ctx, jid); err != nil || local.Found {
		t.Fatalf("got chat settings found=%v err=%v", local.Found, err)
	}

	if err := device.ChatSettings.PutWASARootSecretID(ctx, jid, "secret-id"); err != nil {
		t.Fatal(err)
	}
	if settings.secretSets != 1 {
		t.Fatal("WASA root secret was not delegated to the original store")
	}
}

func TestApplyContactPrivacyIgnoresNilDevice(t *testing.T) {
	applyContactPrivacy(nil, true)
}

func TestPairingReappliesContactPrivacyAfterTheDeviceIsSaved(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		s := deviceTestServer(t, db)
		t.Setenv("WUZAPI_SKIP_CONTACTS", "true")
		jid := types.NewADJID("15551234567", 0, 95)

		device := container.NewDevice()
		applyContactPrivacy(device, contactStoreSkipped())
		client := &MyClient{WAClient: whatsmeow.NewClient(device, nil), userID: "paired", token: "paired", db: db, s: s}
		client.initHistorySource(device)
		device.ID = &jid
		device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
		if err := device.Save(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, discarded := device.Contacts.(discardContactStore); !discarded {
			t.Fatalf("contacts store immediately after Save() is %T, want discardContactStore", device.Contacts)
		}
		if _, discarded := device.ChatSettings.(discardChatSettingsStore); !discarded {
			t.Fatalf("chat settings store immediately after Save() is %T, want discardChatSettingsStore", device.ChatSettings)
		}

		source := client.historySource.Load()
		if source == nil || source.owner != jid.ToNonAD().String() || source.aliases == nil {
			t.Fatal("history source not initialized before PairSuccess")
		}
		if _, ok := source.contacts.(discardContactStore); !ok {
			t.Fatal("history source bypassed contact privacy")
		}

		// WASA root secret must still delegate to the newly initialized SQL store.
		chat := types.NewJID("15557654321", types.DefaultUserServer)
		if err := device.ChatSettings.PutWASARootSecretID(context.Background(), chat, "wasa-secret-1"); err != nil {
			t.Fatalf("PutWASARootSecretID after Save(): %v", err)
		}
		gotSecret, err := device.ChatSettings.GetWASARootSecretID(context.Background(), chat)
		if err != nil || gotSecret != "wasa-secret-1" {
			t.Fatalf("GetWASARootSecretID after Save() = %q, %v; want wasa-secret-1", gotSecret, err)
		}
		// Writing a contact or pinned setting must not persist anything.
		if err := device.Contacts.PutContactName(context.Background(), chat, "Alice", "Alice"); err != nil {
			t.Fatalf("PutContactName: %v", err)
		}
		if err := device.ChatSettings.PutPinned(context.Background(), chat, true); err != nil {
			t.Fatalf("PutPinned: %v", err)
		}
		var contactRows, pinnedRows int
		if err := db.Get(&contactRows, "SELECT COUNT(*) FROM whatsmeow_contacts"); err != nil || contactRows != 0 {
			t.Fatalf("expected 0 whatsmeow_contacts rows, got %d (err=%v)", contactRows, err)
		}
		if err := db.Get(&pinnedRows, "SELECT COUNT(*) FROM whatsmeow_chat_settings WHERE pinned = true"); err != nil || pinnedRows != 0 {
			t.Fatalf("expected 0 pinned whatsmeow_chat_settings rows, got %d (err=%v)", pinnedRows, err)
		}

		// PairSuccess must leave privacy stores intact without racing or double-wrapping.
		insertDeviceTestUser(t, s, "paired", "", "")
		client.myEventHandler(&events.PairSuccess{ID: jid})

		if _, discarded := device.Contacts.(discardContactStore); !discarded {
			t.Fatalf("contacts store after pairing is %T", device.Contacts)
		}
		wrapped, ok := device.ChatSettings.(discardChatSettingsStore)
		if !ok {
			t.Fatalf("chat settings store after pairing is %T", device.ChatSettings)
		}
		if _, doubleWrapped := wrapped.ChatSettingsStore.(discardChatSettingsStore); doubleWrapped {
			t.Fatal("chat settings store was double-wrapped")
		}
	})
}

func TestContactPrivacyConcurrentReadDuringDeviceSave(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		deviceTestServer(t, db)
		device := savedTestDevice(t, "15551234567:95@s.whatsapp.net")
		applyContactPrivacy(device, true)
		ctx := context.Background()

		// After pairing, whatsmeow can save a profile update while another
		// goroutine reads contacts. Under -race even rewriting the same
		// discard store is an unsafe write to the shared interface.
		started := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(started)
			for i := 0; i < 1000; i++ {
				if _, err := device.Contacts.GetAllContacts(ctx); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		<-started
		saveErr := device.Save(ctx)
		if err := <-done; err != nil {
			t.Errorf("read contacts: %v", err)
		}
		if saveErr != nil {
			t.Fatalf("save paired device: %v", saveErr)
		}
		if _, ok := device.Contacts.(discardContactStore); !ok {
			t.Fatalf("contacts store after repeated save is %T", device.Contacts)
		}
	})
}
