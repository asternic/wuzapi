package main

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// SendResponse doesn't expose participants. Recheck with whatsmeow's own
// resolver so privacy filtering stays consistent with the send path.
func checkStatusAudience(ctx context.Context, userID string, device *store.Device, participants func(context.Context, types.JID) ([]types.JID, error), logger zerolog.Logger) {
	if logger.GetLevel() > zerolog.WarnLevel || zerolog.GlobalLevel() > zerolog.WarnLevel {
		return
	}
	own := device.GetJID().ToNonAD()
	if own.IsEmpty() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	list, err := participants(ctx, types.StatusBroadcastJID)
	if err != nil || len(list) == 0 {
		return
	}
	lid := device.GetLID().ToNonAD()
	for _, jid := range list {
		id := jid.ToNonAD()
		if id.IsEmpty() || (id != own && id != lid) {
			return
		}
	}
	_, skipped := device.Contacts.(discardContactStore)
	logger.Warn().Str("userID", userID).Bool("skipContacts", skipped).
		Msg("Status audience check found only the sender; check WhatsApp status privacy and contact sync")
}
