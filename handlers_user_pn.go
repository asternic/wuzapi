package main

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/gorilla/mux"
	"go.mau.fi/whatsmeow/types"
)

var validPNLookupLID = regexp.MustCompile(`^[0-9]+@lid$`)
var validObservedPN = regexp.MustCompile(`^[0-9]+$`)

// whatsmeow shares its LID map between devices. Only a pair observed by this
// live client may be returned. Keep this temporary compatibility cache bounded
// and in memory, independent of history retention and webhook subscriptions.
const maxSessionPhones = 4096

type sessionPhones struct {
	mu    sync.Mutex
	byLID map[string]string
	order []string
	next  int
}

func (p *sessionPhones) observe(src types.MessageSource) {
	// A PN sender's SenderAlt can be filled from the shared store by
	// whatsmeow. Only trust phone metadata accompanying a primary LID.
	lid, pn := src.Sender, src.SenderAlt
	if src.IsFromMe {
		lid, pn = src.Chat, src.RecipientAlt
	}
	if lid.Server != types.HiddenUserServer || pn.Server != types.DefaultUserServer ||
		!validObservedPN.MatchString(lid.User) || !validObservedPN.MatchString(pn.User) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byLID == nil {
		p.byLID = make(map[string]string)
	}
	if _, exists := p.byLID[lid.User]; !exists {
		if len(p.order) < maxSessionPhones {
			p.order = append(p.order, lid.User)
		} else {
			delete(p.byLID, p.order[p.next])
			p.order[p.next] = lid.User
			p.next = (p.next + 1) % maxSessionPhones
		}
	}
	p.byLID[lid.User] = pn.User
}

func (p *sessionPhones) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byLID, p.order, p.next = nil, nil, 0
}

func (p *sessionPhones) get(lid string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byLID[lid]
}

// Both registrations must agree, including during client replacement.
func (cm *ClientManager) phoneLookupSession(user string) *MyClient {
	cm.RLock()
	defer cm.RUnlock()
	c := cm.myClients[user]
	if c == nil || c.userID != user || c.WAClient == nil || c.WAClient != cm.whatsmeowClients[user] {
		return nil
	}
	return c
}

func (s *server) GetUserPN() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		raw := mux.Vars(r)["lid"]
		if !validPNLookupLID.MatchString(raw) {
			s.Respond(w, r, http.StatusBadRequest, errors.New("expected a numeric LID ending in @lid"))
			return
		}
		user := r.Context().Value("userinfo").(Values).Get("Id")
		session := clientManager.phoneLookupSession(user)
		if session == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("no session"))
			return
		}
		lid := types.NewJID(strings.TrimSuffix(raw, "@lid"), types.HiddenUserServer)
		observed := session.observedPhones.get(lid.User)
		missing := errors.New("phone number unavailable for this LID")
		if observed == "" {
			s.Respond(w, r, http.StatusNotFound, missing)
			return
		}
		// The shared mapping may invalidate an observation, never authorize one.
		device := session.WAClient.Store
		if device == nil || device.LIDs == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("phone lookup unavailable"))
			return
		}
		pn, err := device.LIDs.GetPNForLID(r.Context(), lid)
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("phone lookup failed"))
			return
		}
		if pn != types.NewJID(observed, types.DefaultUserServer) || clientManager.phoneLookupSession(user) != session || session.observedPhones.get(lid.User) != observed {
			s.Respond(w, r, http.StatusNotFound, missing)
			return
		}
		s.respondWithJSON(w, http.StatusOK, map[string]any{"code": 200, "success": true, "data": map[string]string{"lid": lid.String(), "pn": pn.String()}})
	}
}
