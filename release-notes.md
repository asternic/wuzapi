## WuzAPI 1.1.3

WuzAPI 1.1.3 adds session alerts, hardens PostgreSQL token lookups and fixes error 479 when sending lists.

### Before upgrading

- Back up the database. Migration 20 changes PostgreSQL user token comparisons to `COLLATE "C"` and rebuilds the unique index. Plan for a table lock on `users` during the rebuild. SQLite retains its binary comparison. (#483)
- Existing credentials remain valid. New and replacement user tokens must be valid UTF-8 without NUL and at most 1024 bytes after trimming. No token rotation or device pairing is required for this upgrade.
- If upgrading from before 1.1.2, [check for duplicate user tokens](https://github.com/asternic/wuzapi/blob/v1.1.3/README.md#user-token-uniqueness-upgrade) before starting the service.

### Production webhooks

- WuzAPI now forwards `AccountReachoutTimelock` and `StreamReplaced` to subscribers. Check `GET /webhook` and [add these alerts and LoggedOut](https://github.com/asternic/wuzapi/blob/v1.1.3/README.md#production-session-alerts) to your existing events. `All` includes them automatically. (#476, #485)
- Pause outreach when WhatsApp reports an active restriction. WuzAPI logs the notification at WARN regardless of the subscription. Webhook delivery may occur after logout.

### API and reliability

- Fixed duplicate business nodes in `POST /chat/send/list` that caused WhatsApp error 479. (#482)
- Added `GET /user/pn/{lid}` and `user.pn` for phone numbers previously observed by the requesting session. (#480)
- Enable `WUZAPI_RESPECT_DISAPPEARING_MESSAGES=true` to apply known chat timers to outgoing messages. This feature is off by default. (#462, #463)
- Fixed channel media uploads, constrained FFmpeg input handling and improved cleanup of S3 media. (#461, #464, #476)
- Improved passkey events, session teardown, RabbitMQ reconnection, SQLite migration and shutdown handling. (#465, #471, #472, #474, #475)

### Contributors

Thanks to @CaputoDavide93, @ThiagoBauken, @asternic, @bernardoruz and @jonathanromeiro-master.

[API reference](https://github.com/asternic/wuzapi/blob/v1.1.3/API.md) · [Full changelog](https://github.com/asternic/wuzapi/compare/v1.1.2...v1.1.3)

## WuzAPI 1.1.2

WuzAPI 1.1.2 improves app state recovery, adds channel and community APIs, and expands message sending and webhook coverage.

### Before upgrading

- **Back up your database and check for duplicate user tokens.** Migration 18 adds a unique index on `users.token` in SQLite and PostgreSQL. Duplicate values, including repeated empty strings, stop startup. Assign distinct, non-empty tokens to the affected accounts and update their clients before retrying. WuzAPI leaves existing credentials unchanged. New duplicate tokens return HTTP 409. (#445)
- Run this query to find affected user IDs without printing credentials.

```sql
SELECT id FROM users
WHERE token IS NULL OR TRIM(token) = ''
   OR token IN (SELECT token FROM users GROUP BY token HAVING COUNT(*) > 1)
ORDER BY id;
```

- **Review webhook consumers subscribed to `All`.** They now receive API sends and more state changes. Check `type` and `source` before auto-replying. A poll vote can arrive both inside `Message` and as `PollVote`. Process it once. (#429, #446)
- **Update message filters.** In new incoming events, `event.Info.StanzaTag` replaces `event.Info.IsNewsletterStatus`. To identify channel statuses, check for `status` and a sender on `@newsletter`. Contact statuses also use `status`. Handle `event.Action: null` on `Contact` removal. Older history entries may still carry the previous fields. (#458)

### WhatsApp sessions and synchronization

- Updated whatsmeow to `64f1e9c15737`. A valid, consecutive patch can now apply despite a local LTHash mismatch, reducing recurring 409 errors on archive, unread, mute and pin operations. Full snapshots still require verification. Sync respects server backoff, reconnects handle unanswered handshakes, and encrypted contact statuses can reach events and history. Missing LIDs now produce an error beginning with `recipient is not on WhatsApp`. (#458)
- Added `POST /session/appstate/reset` and `session.appstate.reset` for persistent failures after ordinary recovery. **This last resort logs out every linked device, including the current session.** Each must be paired again. It requires explicit collections and `Confirm: true` and never runs automatically. (#455)
- Stagger startup reconnects with `WUZAPI_STARTUP_CONNECT_GAP`, prioritize users with `WUZAPI_STARTUP_CONNECT_FIRST` and optionally set an RFC3339 cutoff with `WUZAPI_STARTUP_CONNECT_UNTIL`. The default still starts sessions together. (#456)
- Fixed QR and passkey cleanup, pairing errors and unavailable-message requests to the primary device. (#416, #433, #438, #442)

### Messaging, media and events

- Added channel management, channel and group metrics, community endpoints and a `groupParticipants` summary in `GroupInfo`. (#427, #428)
- Added `POST /chat/send/raw` with validation, history and RabbitMQ support, voice call buttons, validated native flow buttons and explicit button envelopes. `LinkPreviewURL` lets an HTTPS page supply the preview while the first link in the message remains the destination. (#410, #411, #412, #421, #457)
- Bare Brazilian mobile numbers can resolve with or without the ninth digit. Explicit JIDs are preserved. (#426)
- FFmpeg converts incompatible voice notes to Ogg/Opus and videos to MP4 H.264/AAC. Docker includes FFmpeg. For native deployments, install FFmpeg to enable conversion. Set `"convert": false` per request to keep the original bytes. Channel downloads now support unencrypted media and URL fallback. (#425, #444)
- Subscribe to `SendMessage` or `All` for API sends with `source: "api"` on webhooks and stdio. RabbitMQ retains its existing `Message` delivery. Added label, chat, contact, star, poll vote and call rejection events. (#429, #430, #431, #446)
- Fixed history retention on SQLite, preservation of non-text messages and delivery of queued webhooks during session shutdown. (#417, #418, #432)

### Security and operations

- Enable certificate verification with `WUZAPI_WEBHOOK_VERIFY_TLS=true`. The sample configuration enables it. The runtime default remains false. Install private CAs in the system trust store before enabling verification. (#453)
- Set `WUZAPI_SKIP_CONTACTS=true` to skip storing synced contact names and chat settings. Existing rows remain. Status broadcasts to all contacts or exclusion lists may reach only the linked account in this mode. (#450)
- Redacted tokens from access logs, limited logging of unhandled events, tightened outbound IP checks and fixed stdio path and query encoding. (#423, #435, #440, #443)
- Fixed webhook HMAC loading, concurrent cache updates, stale credentials and S3 object paths, public URLs and PostgreSQL fallback queries. (#419, #436, #439, #441, #445, #451)

### Contributors

Thanks to @FelipeSC17, @Rustam751, @SilvioLucasDev, @ThiagoBauken, @albertparis, @asternic, @bernardoruz, @gusnips, @marceloangelim, @mateusememe and @pedro-pscunha.

[API reference](https://github.com/asternic/wuzapi/blob/v1.1.2/API.md) · [Full changelog](https://github.com/asternic/wuzapi/compare/v1.1.1...v1.1.2)

## WuzAPI 1.1.1

### Added

- Added `POST /chat/deletechat` and stdio `chat.deletechat` to delete a conversation across the account's linked devices. This does not delete WuzAPI's stored message history. (#406)
- Added `selectableCount` to `/chat/send/poll` for multiple-answer polls. Omission keeps the single-answer default; 0 allows any number of answers. (#403)
- Added `sent_at` to message history to expose the send time reported by WhatsApp, separately from the local storage `timestamp`. (#395)
- Added automatic recovery for app state collections that fail to sync, using a full resync followed by a request to the primary phone when necessary. Enabled by default; disable with `WUZAPI_APPSTATE_RECOVERY=false`. (#396)
- Added `DELETE /admin/users/{id}/preserve-devices`, its stdio equivalent, and a dashboard recovery action for ambiguous device ownership. The action removes the instance, history and files while preserving WhatsApp device credentials without remote logout.
- Added opt-in `WUZAPI_IGNORE_GROUP_EVENTS=true` to discard inbound group events before media downloads, local history persistence and event delivery. Disabled by default. (#408)
- Added `WUZAPI_HISTORY_TRIM_INTERVAL` to control how often retention is enforced per user and chat. The default of 1 trims on every saved message.

### Fixed

- Consolidated SQLite application and WhatsApp storage in `dbdata/main.db`, with automatic migration of legacy `users.db` tables, fixing history persistence. (#392)
- Scoped the history index to the authenticated user, preventing exposure of other users' chat identifiers and last-message times. (#407)
- Fixed PostgreSQL history save lock ordering and allowed saves for separate chats of the same user to run concurrently. (#401)
- Persisted outgoing polls, reactions, edits and deletes in local history when history is enabled, including corrected newsletter action IDs. (#400, #402)
- Fixed PostgreSQL `sent_at` timezone handling so send times preserve the same instant across database session time zones.
- Canceled pending QR waits during session shutdown to prevent stale pairing attempts. (#405)
- Fixed login session status key casing and added chat and entry-kind context to HistorySync logs for messages without a sender. (#399)

### Release automation

- Docker publishing now verifies that the release tag's commit belongs to the history of `main` before logging in to Docker Hub or building images. Tags pointing to commits exclusive to other branches are rejected.

### Upgrade notes

- Stop older instances and back up `dbdata` before upgrading SQLite deployments. Legacy `users.db` tables migrate once into `main.db`; `users.db` remains as a pre-migration copy and is no longer kept in sync. Migration aborts rather than merging objects with conflicting names.
- Database migration 16 adds `message_history.sent_at`; migration 17 converts that column to `TIMESTAMPTZ` on PostgreSQL. Both run automatically on startup; the timezone conversion is not needed on SQLite.
- `sent_at` is omitted when unknown, including for previously stored rows. History results remain ordered by storage `timestamp`. Existing timezone-less PostgreSQL values are interpreted as UTC; offsets already lost by older writes outside UTC cannot be recovered automatically.
- With `WUZAPI_HISTORY_TRIM_INTERVAL` greater than 1, chats can temporarily exceed their retention limit until a later save triggers trimming. Counters reset on restart. Keep the default of 1 for enforcement on every save.
- App state recovery may require opening WhatsApp on the primary phone before settings operations succeed. Device-preserving deletion leaves devices linked; create and pair a new instance to record exact ownership when reusing the number.

**Full changelog:** https://github.com/asternic/wuzapi/compare/v1.1.0...v1.1.1

## WuzAPI 1.1.0

### Added

- Added the Svelte messaging client at `/client/`, with chats, contacts, groups, paginated history, attachments, avatars, and voice recording and playback. Added conversation listing, message pagination and voice-upload API endpoints.
- Added an admin proxy pool with per-proxy device capacity, automatic session assignment, dashboard management and explicit release of assignments.
- Added native image carousel messages through `/chat/send/carousel`. (#387)
- Added WhatsApp label editing and chat/message associations, conversation mute and unread settings, conversation pinning, message stars, played receipts, encrypted poll voting, and business profile lookup.
- Added automatic mentions from `@number` text, group mention-all support, and dashboard controls for mentions and copying group IDs. (#389, #390)
- Added group member-add mode controls on group creation and through `/group/memberaddmode`. (#385)
- Added newsletter join, leave and mute endpoints.
- Added `WUZAPI_AUTO_PRESENCE` to configure automatic presence after connection, `LOG_LEVEL` for application log filtering, and closed-socket session recovery controlled by `WUZAPI_SOCKET_RECOVERY`.
- Reworked attachment processing to use temporary files and bounded concurrency, reducing memory use. Added `WUZAPI_MEDIA_TMPDIR` and `WUZAPI_MEDIA_CONCURRENCY`.

### Fixed

- Updated the pinned Whatsmeow dependency and adapted blocklist handling.
- Fixed device ownership, stale-session cleanup and startup reconnect behavior. (#386, #388)
- Enforced per-chat history retention across live, outgoing and HistorySync messages, and improved complete user deletion cleanup.
- Persisted HistorySync edits, repaired legacy edit events when redelivered, and corrected group HistorySync sender resolution. (#370, #371, #381)
- Prevented credentials from leaking into logs and serialized shared RabbitMQ channel access during concurrent publishing. (#363)
- Improved document MIME detection from data URLs and filenames, automatic mention boundaries, audio caption handling and destination validation. (#374)
- Preserved handler failure messages in API error responses and validated sender identifiers when revoking group messages.
- Moved routine per-event traffic and expected webhook skip notices to debug logging, and fixed log-level loading after `.env` configuration. (#359, #377)

### Upgrade notes

- Database migrations 14 and 15 run automatically on startup, adding the proxy pool, user proxy assignments and explicit device ownership (`device_jid`) for SQLite and PostgreSQL.
- The web client requires a user token and enabled message history for polling. Browser voice recording requires HTTPS or localhost, and server-side FFmpeg with libopus. Built client assets are included; Node.js is only needed to rebuild them.
- Store media temporary files on a writable disk-backed directory or mounted volume that supports file locks. A tmpfs still consumes RAM. Media concurrency defaults to 2.
- Automatic presence defaults to `available`. Set `WUZAPI_AUTO_PRESENCE=unavailable` to preserve primary-phone push notifications; this also affects contact presence updates.
- When all enabled pool proxies are full, `WUZAPI_PROXY_POOL_FALLBACK=block` refuses connection with HTTP 503 by default. Use `direct` only if connecting without a proxy is intended.
- Closed-socket recovery is enabled by default and reconnects the session without retrying the failed message. Clients still receive the original send error.
- A history setting of 0 disables local persistence without suppressing HistorySync webhooks. Repair of legacy edits depends on WhatsApp redelivery and does not backfill existing history.

**Full changelog:** https://github.com/asternic/wuzapi/compare/v1.0.9...v1.1.0

## WuzAPI 1.0.9

### Added

- Added `/chat/pin` to pin and unpin WhatsApp messages. (#336)
- Completed pairing history sync configuration with SQLite and PostgreSQL support, API and dashboard controls, and per-user history requests. Supersedes #361.

### Fixed

- Updated Whatsmeow to resolve "Client outdated" (405) login failures. (#368)
- Fixed empty JIDs in `/session/status` after QR pairing and improved device lookup when reconnecting. (#333)
- Limited full webhook payload logging to small payloads to avoid excessive log output. (#352)
- Replaced the incomplete history sync loop with Whatsmeow's native history-window request during pairing, keeping sync days separate from message retention.

### Release automation

- GitHub releases now trigger Docker image publishing for Linux amd64 and arm64, with versioned and `latest` tags.

### Upgrade notes

- Database migration 13 runs automatically on startup and adds `days_to_sync_history`. Existing values are preserved; new settings default to 0 (WhatsApp's normal sync behavior).
- Configure `days_to_sync_history` (0–365) before starting a new pairing through the dashboard, admin user API, or `POST /session/history`. Changing it does not trigger backfill on an already linked account or an ordinary reconnect. WhatsApp and the phone determine the history available.
- `history` remains the separate local message retention count per chat.
- Building from source now requires Go 1.26.0 or newer.

**Full changelog:** https://github.com/asternic/wuzapi/compare/v1.0.8...v1.0.9
