package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"hash/fnv"
	"strconv"
	"sync"

	"github.com/patrickmn/go-cache"
)

// Bounded lock striping serializes mutations and cache fills for a token without
// keeping credentials or an ever-growing lock registry. Cached Values remain
// immutable, so ordinary readers can keep using their request snapshots.
var userInfoCacheLocks [128]sync.Mutex

// Session operations take this lock before any cache stripe. Keep the two
// lock sets separate because invalidation takes every cache stripe.
var sessionTokenLocks [128]sync.RWMutex

func sessionTokenLock(userID string) *sync.RWMutex {
	h := fnv.New64a()
	_, _ = h.Write([]byte(userID))
	return &sessionTokenLocks[h.Sum64()%uint64(len(sessionTokenLocks))]
}

func userInfoCacheLock(token string) *sync.Mutex {
	h := fnv.New64a()
	_, _ = h.Write([]byte(token))
	return &userInfoCacheLocks[h.Sum64()%uint64(len(userInfoCacheLocks))]
}

// updateCachedUserInfo applies only the requested fields to the latest entry.
// A missing/deleted entry is never recreated from an old request snapshot.
func updateCachedUserInfo(token string, fields map[string]string) bool {
	return updateOwnedUserInfo(token, "", fields)
}

// Check ownership under the write lock so a reassigned token cannot redirect a late update.
func updateOwnedUserInfo(token, userID string, fields map[string]string) bool {
	if token == "" {
		return false
	}
	mu := userInfoCacheLock(token)
	mu.Lock()
	defer mu.Unlock()
	current, found := userinfocache.Get(token)
	if !found {
		return false
	}
	old, ok := current.(Values)
	if !ok || (userID != "" && old.Get("Id") != userID) {
		return false
	}
	values := make(map[string]string, len(old.m)+len(fields))
	for key, value := range old.m {
		values[key] = value
	}
	for key, value := range fields {
		values[key] = value
	}
	userinfocache.Set(token, Values{m: values}, cache.NoExpiration)
	return true
}

func deleteCachedUserInfo(token string) {
	mu := userInfoCacheLock(token)
	mu.Lock()
	defer mu.Unlock()
	userinfocache.Delete(token)
}

// Account deletion/token rotation must invalidate every cached credential for
// that account, including a fill that began before the database change. Acquire
// stripes in order; token-scoped operations never acquire a second stripe.
func invalidateCachedUserInfo(userID string) {
	for i := range userInfoCacheLocks {
		userInfoCacheLocks[i].Lock()
	}
	defer func() {
		for i := len(userInfoCacheLocks) - 1; i >= 0; i-- {
			userInfoCacheLocks[i].Unlock()
		}
	}()
	for token, item := range userinfocache.Items() {
		if info, ok := item.Object.(Values); ok && info.Get("Id") == userID {
			userinfocache.Delete(token)
		}
	}
}

// Hold the same token lock through the database read and cache fill. An update
// or invalidation arriving during a cold load is applied after that fill.
func loadCachedUserInfo(token string, load func() (Values, bool, error)) (Values, bool, error) {
	mu := userInfoCacheLock(token)
	mu.Lock()
	defer mu.Unlock()
	if current, found := userinfocache.Get(token); found {
		info, ok := current.(Values)
		return info, ok, nil
	}
	info, found, err := load()
	if err == nil && found {
		userinfocache.Set(token, info, cache.NoExpiration)
	}
	return info, found, err
}

func (s *server) cachedUserInfo(ctx context.Context, token string) (Values, bool, error) {
	return loadCachedUserInfo(token, func() (Values, bool, error) {
		var id, name, webhook, jid, events, proxy, qrCode, s3Enabled, mediaDelivery string
		var history int
		var hmacKey []byte
		err := s.db.QueryRowContext(ctx, `SELECT id,name,webhook,jid,events,COALESCE(proxy_url,''),qrcode,
		COALESCE(history,0),hmac_key,CASE WHEN s3_enabled THEN 'true' ELSE 'false' END,
		COALESCE(NULLIF(media_delivery,''),'base64') FROM users WHERE token=$1 LIMIT 1`, token).
			Scan(&id, &name, &webhook, &jid, &events, &proxy, &qrCode, &history, &hmacKey, &s3Enabled, &mediaDelivery)
		if err == sql.ErrNoRows {
			return Values{}, false, nil
		}
		if err != nil {
			return Values{}, false, err
		}
		info := Values{m: map[string]string{
			"Id": id, "Name": name, "Token": token, "Webhook": webhook, "Jid": jid,
			"Events": events, "Proxy": proxy, "Qrcode": qrCode, "History": strconv.Itoa(history),
			"HasHmac": strconv.FormatBool(len(hmacKey) > 0), "HmacKeyEncrypted": base64.StdEncoding.EncodeToString(hmacKey),
			"S3Enabled": s3Enabled, "MediaDelivery": mediaDelivery,
		}}
		return info, true, nil
	})
}
