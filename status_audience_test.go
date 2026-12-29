package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestStatusAudienceWarning(t *testing.T) {
	own := types.NewJID("111111", types.DefaultUserServer)
	deviceID := own
	deviceID.Device = 3
	lid := types.NewJID("222222", types.HiddenUserServer)
	other := types.NewJID("333333", types.DefaultUserServer)
	device := &store.Device{ID: &deviceID, LID: lid, Contacts: discardContactStore{}}
	for _, tc := range []struct {
		name string
		list []types.JID
		err  error
		warn bool
	}{
		{"self", []types.JID{own}, nil, true},
		{"own aliases", []types.JID{lid, own}, nil, true},
		{"another recipient", []types.JID{other, own}, nil, false},
		{"another server", []types.JID{types.NewJID(own.User, types.HiddenUserServer)}, nil, false},
		{"unknown", nil, nil, false},
		{"timeout", []types.JID{own}, context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			checkStatusAudience(t.Context(), "42", device, func(ctx context.Context, to types.JID) ([]types.JID, error) {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second || to != types.StatusBroadcastJID {
					t.Fatal("expected bounded status lookup")
				}
				return tc.list, tc.err
			}, zerolog.New(&buf))
			got := buf.String()
			if !tc.warn && got != "" {
				t.Fatalf("unexpected log: %s", got)
			}
			if tc.warn {
				for _, want := range []string{`"level":"warn"`, `"userID":"42"`, `"skipContacts":true`, "only the sender"} {
					if !strings.Contains(got, want) {
						t.Errorf("missing %s in %s", want, got)
					}
				}
				if strings.Contains(got, own.User) || strings.Contains(got, lid.User) {
					t.Error("logged account identifier")
				}
			}
		})
	}
}
