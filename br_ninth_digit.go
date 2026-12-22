package main

// Brazilian ninth-digit resolution.
//
// Many Brazilian mobile accounts were registered before the ninth digit and
// still live under the 12-digit number (55 + DDD + 8 digits), while CRMs store
// the 13-digit form (or the reverse). Sending to the wrong form silently goes
// nowhere. For bare Brazilian mobile numbers that are not already mapped to a
// LID, ask WhatsApp which form exists and send to that one. Results are cached;
// when WhatsApp cannot answer, the number is used as given (legacy behavior).

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog/log"
	"go.mau.fi/whatsmeow/types"
)

type onWhatsAppFunc func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error)

var brNumberCache = cache.New(24*time.Hour, time.Hour)

type brLookupCall struct {
	done chan struct{}
	resp []types.IsOnWhatsAppResponse
	err  error
}

var (
	brLookupMu       sync.Mutex
	brLookupInFlight = make(map[string]*brLookupCall)
)

func brCanonicalKey(variants []string) string {
	if len(variants) == 2 && len(variants[1]) > len(variants[0]) {
		return variants[1]
	}
	return variants[0]
}

func doBrazilianLookup(ctx context.Context, check onWhatsAppFunc, variants []string) ([]types.IsOnWhatsAppResponse, error) {
	key := brCanonicalKey(variants)
	brLookupMu.Lock()
	if call, ok := brLookupInFlight[key]; ok {
		brLookupMu.Unlock()
		select {
		case <-call.done:
			if call.err == nil {
				return call.resp, nil
			}
			// Leader failed (e.g. another tenant's disconnected session); try with our own client.
			lookupCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			query := make([]string, len(variants))
			for i, v := range variants {
				query[i] = "+" + v
			}
			return check(lookupCtx, query)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &brLookupCall{done: make(chan struct{})}
	brLookupInFlight[key] = call
	brLookupMu.Unlock()

	go func() {
		defer func() {
			brLookupMu.Lock()
			delete(brLookupInFlight, key)
			brLookupMu.Unlock()
			close(call.done)
		}()
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		query := make([]string, len(variants))
		for i, v := range variants {
			query[i] = "+" + v
		}
		call.resp, call.err = check(lookupCtx, query)
	}()

	select {
	case <-call.done:
		return call.resp, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func usableBrazilianJID(r types.IsOnWhatsAppResponse) (types.JID, bool) {
	if !r.IsIn {
		return types.EmptyJID, false
	}
	if r.JID.User != "" && (r.JID.Server == types.DefaultUserServer || r.JID.Server == types.HiddenUserServer) {
		return r.JID.ToNonAD(), true
	}
	if r.PhoneNumber.User != "" && r.PhoneNumber.Server == types.DefaultUserServer {
		return r.PhoneNumber.ToNonAD(), true
	}
	return types.EmptyJID, false
}

func matchBrazilianVariant(r types.IsOnWhatsAppResponse, variant string) bool {
	if r.JID.Server == types.DefaultUserServer && r.JID.User != "" {
		return r.JID.User == variant
	}
	if r.PhoneNumber.Server == types.DefaultUserServer && r.PhoneNumber.User != "" {
		return r.PhoneNumber.User == variant
	}
	return strings.TrimPrefix(r.Query, "+") == variant
}

// brazilianVariants returns the number and its alternate ninth-digit form, or
// nil when the number is not a Brazilian mobile number.
func brazilianVariants(user string) []string {
	if len(user) < 12 || user[:2] != "55" || user[2] == '0' || user[3] == '0' {
		return nil
	}
	switch len(user) {
	case 13: // 55 DD 9XXXXXXXX
		if user[4] == '9' && user[5] >= '6' {
			return []string{user, user[:4] + user[5:]}
		}
	case 12: // 55 DD XXXXXXXX (mobiles start with 6-9)
		if user[4] >= '6' {
			return []string{user, user[:4] + "9" + user[4:]}
		}
	}
	return nil
}

func resolveBrazilianNumber(ctx context.Context, check onWhatsAppFunc, recipient types.JID) types.JID {
	if check == nil || recipient.Server != types.DefaultUserServer || recipient.Device != 0 {
		return recipient
	}
	variants := brazilianVariants(recipient.User)
	if variants == nil {
		return recipient
	}
	if cached, ok := brNumberCache.Get(recipient.User); ok {
		if jid, err := types.ParseJID(cached.(string)); err == nil {
			return jid
		}
	}
	resp, err := doBrazilianLookup(ctx, check, variants)
	if err != nil {
		log.Warn().Err(err).Msg("Brazilian number check failed; sending to the number as given")
		return recipient
	}
	// A single account can serve both forms. With multiple accounts, each
	// variant must identify exactly one JID, independent of response order.
	matches := make(map[string]types.JID, len(variants))
	var found types.JID
	multiple := false
	for _, r := range resp {
		jid, ok := usableBrazilianJID(r)
		if !ok {
			continue
		}
		if found.IsEmpty() {
			found = jid
		} else if found != jid {
			multiple = true
		}
		for _, v := range variants {
			if !matchBrazilianVariant(r, v) {
				continue
			}
			if prev, exists := matches[v]; exists && prev != jid {
				// Keep conflicts marked even if a later record repeats a match.
				matches[v] = types.EmptyJID
			} else {
				matches[v] = jid
			}
		}
	}
	if found.IsEmpty() {
		log.Debug().Str("phone", recipient.User).Msg("Brazilian number not found on WhatsApp in either form; sending as given")
		if len(resp) > 0 {
			brNumberCache.Set(recipient.User, recipient.String(), 30*time.Minute)
		}
		return recipient
	}
	if multiple {
		for v, jid := range matches {
			if !jid.IsEmpty() {
				brNumberCache.Set(v, jid.String(), cache.DefaultExpiration)
			}
		}
		found = matches[recipient.User]
		if found.IsEmpty() {
			return recipient
		}
	} else {
		for _, v := range variants {
			brNumberCache.Set(v, found.String(), cache.DefaultExpiration)
		}
	}
	if found != recipient {
		log.Info().Str("given", recipient.User).Str("resolved", found.String()).Msg("Brazilian number resolved")
	}
	return found
}
