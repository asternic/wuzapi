package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// A synthetic type keeps coverage of the default branch when upstream event
// types become supported by WuzAPI.
type unhandledLoggingFixture struct {
	JID  types.JID
	Name string
}

func TestUnhandledEventLogsOnlyItsType(t *testing.T) {
	preserveLogLevel(t)
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	previous := log.Logger
	var output bytes.Buffer
	log.Logger = zerolog.New(&output)
	t.Cleanup(func() { log.Logger = previous })
	const phone, name = "15550001111", "private-name-fixture"
	jid := types.NewJID(phone, types.DefaultUserServer)
	for _, event := range []any{&events.UserStatusMute{JID: jid}, &unhandledLoggingFixture{JID: jid, Name: name}} {
		output.Reset()
		(&MyClient{}).myEventHandler(event)
		logged := output.String()
		if !strings.Contains(logged, "Unhandled event") || !strings.Contains(logged, fmt.Sprintf("%T", event)) {
			t.Fatalf("missing event type diagnostic: %s", logged)
		}
		for _, sensitive := range []string{phone, name} {
			if strings.Contains(logged, sensitive) {
				t.Fatalf("event data exposed: %s", logged)
			}
		}
	}
}
