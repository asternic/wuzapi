package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
)

const appStateResetTimeout = 30 * time.Second

var errAppStateResetNotConfirmed = errors.New("Confirm must be true: resetting app state logs out every linked device of this account, including this session, and each one must be linked again")

// appStateResetSender sends the reset notification for a user. Injected so the
// handler can be tested without a WhatsApp connection.
type appStateResetSender func(ctx context.Context, userID string, collections []appstate.WAPatchName) (whatsmeow.SendResponse, error)

func appStateResetValidNames() string {
	names := make([]string, len(appstate.AllPatchNames))
	for i, name := range appstate.AllPatchNames {
		names[i] = string(name)
	}
	return strings.Join(names, ", ")
}

// appStateResetCollections validates the request and returns the requested
// collections without duplicates, in the order given.
func appStateResetCollections(reader io.Reader) ([]appstate.WAPatchName, error) {
	var request struct {
		Collections []string
		Confirm     bool
	}
	if err := decodeAPIRequest(reader, &request); err != nil {
		return nil, err
	}
	if len(request.Collections) == 0 {
		return nil, fmt.Errorf("Collections is required; valid names: %s", appStateResetValidNames())
	}
	known := make(map[appstate.WAPatchName]bool, len(appstate.AllPatchNames))
	for _, name := range appstate.AllPatchNames {
		known[name] = true
	}
	seen := make(map[appstate.WAPatchName]bool, len(request.Collections))
	collections := make([]appstate.WAPatchName, 0, len(request.Collections))
	for _, value := range request.Collections {
		name := appstate.WAPatchName(value)
		if !known[name] {
			return nil, fmt.Errorf("unknown collection %q; valid names: %s", value, appStateResetValidNames())
		}
		if !seen[name] {
			seen[name] = true
			collections = append(collections, name)
		}
	}
	if !request.Confirm {
		return nil, errAppStateResetNotConfirmed
	}
	return collections, nil
}

// sendAppStateReset sends whatsmeow's fatal app state exception notification
// to the account's own primary device, the same peer message
// Client.SendPeerMessage sends.
func sendAppStateReset(ctx context.Context, userID string, collections []appstate.WAPatchName) (whatsmeow.SendResponse, error) {
	client := clientManager.GetWhatsmeowClient(userID)
	if client == nil {
		return whatsmeow.SendResponse{}, errors.New("no session")
	}
	ownJID, err := ownPrimaryJID(client)
	if err != nil {
		return whatsmeow.SendResponse{}, err
	}
	if !client.IsConnected() {
		return whatsmeow.SendResponse{}, errors.New("not connected")
	}
	message := whatsmeow.BuildFatalAppStateExceptionNotification(collections...)
	return sendPeerMessageWithRecovery(userID, client, ctx, ownJID, message, whatsmeow.SendRequestExtra{Peer: true})
}

// ResetAppState asks the primary device to reset the given app state
// collections. It is a last resort for collections whose server snapshot never
// verifies (for example "mismatching LTHash") and that the primary device does
// not repair when asked for a fresh copy, which leaves every write to them
// (archive, pin, mute, unread, labels) failing with a 409 conflict. The primary
// device then resets those collections and logs out every linked device,
// including this session, so all of them must be linked again. It never runs
// automatically and requires Confirm: true.
func (s *server) ResetAppState(send appStateResetSender) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		collections, err := appStateResetCollections(r.Body)
		if err != nil {
			s.Respond(w, r, http.StatusBadRequest, err)
			return
		}
		userID := r.Context().Value("userinfo").(Values).Get("Id")
		names := make([]string, len(collections))
		for i, name := range collections {
			names[i] = string(name)
		}

		ctx, cancel := context.WithTimeout(context.Background(), appStateResetTimeout)
		defer cancel()
		resp, err := send(ctx, userID, collections)
		if err != nil {
			log.Warn().Str("userID", userID).Strs("collections", names).Err(err).Msg("Failed to send app state reset request")
			s.Respond(w, r, http.StatusInternalServerError, fmt.Errorf("failed to send app state reset request: %w", err))
			return
		}
		log.Warn().Str("userID", userID).Strs("collections", names).Str("messageID", resp.ID).Msg("App state reset requested; the primary device will log out all linked devices")

		data, err := json.Marshal(map[string]interface{}{
			"Details":     "App state reset requested; the primary device will log out all linked devices",
			"Id":          resp.ID,
			"Collections": names,
		})
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, err)
			return
		}
		s.Respond(w, r, http.StatusOK, string(data))
	}
}
