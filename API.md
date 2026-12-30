# API Reference

The API supports two authentication methods:

1. **User Token**: For regular endpoints, use the `Authorization` header with the user's token value.
2. **Admin Token**: For admin endpoints (/admin/**), use the `Authorization` header with the admin token value (set in WUZAPI_ADMIN_TOKEN).

### Request Requirements

* Content-Type: application/json (JSON-encoded body)
* Authentication: Include the `Authorization` header in all requests.

---

## Message destinations (`Phone`)

For message send endpoints using `Phone`, the field accepts a destination identifier, not only a telephone number:

- International phone digits, such as `5491155554444`. A single leading `+` and surrounding whitespace remain accepted. Do not include spaces, parentheses, or hyphens inside a bare number.
- A full phone-number JID, such as `5491155554444@s.whatsapp.net`.
- A full LID JID, such as `987654321012345@lid`. Use the complete JID received in an event; a LID is not a telephone number and may have no known phone mapping.
- A full group JID, such as `120363000000000000@g.us`, where the endpoint supports groups. Endpoint-specific restrictions still apply (for example, carousels only accept direct account destinations).

Full JIDs retain their existing routing semantics. Bare numeric identifiers use cached PN/LID mappings; unknown values retain the phone-number fallback. If a bare identifier matches both a PN and a LID, specify `@s.whatsapp.net` or `@lid` explicitly. Keep identifiers as JSON strings to preserve leading zeroes and large values.

The current WuzAPI `Phone` field does not resolve literal usernames (such as `@alice`) or Cloud API BSUIDs (such as `US.13491208655302741918`) into WhatsApp Web destinations. This does not prevent replying to an account with a hidden phone number: use the full chat JID received through the linked WhatsApp session, including `@lid` when provided. Do not manufacture a JID by appending a server suffix to a username or BSUID; this API has no supported conversion for those values. If only a username or a Cloud API BSUID is available, a supported identifier-resolution mechanism or the corresponding Cloud API integration is needed. Malformed destinations are rejected by message destination validation; validation does not verify that an account exists or that a message was delivered.

The same rules apply to `params.Phone` for mapped stdio methods such as `chat.send.text`:

```json
{"jsonrpc":"2.0","id":"send-1","method":"chat.send.text","params":{"token":"YOUR_USER_TOKEN","Phone":"987654321012345@lid","Body":"Hello"}}
```

For replies, preserve the full chat JID supplied by the incoming event instead of stripping its suffix or requiring a telephone number. A successful send response is not a delivery receipt; use delivery/read events to track delivery.

### Using identifiers across endpoints

Keep the full JID as a string. For example, reply to a direct message with `{"Phone":"456@lid","Body":"Hello"}`. For groups, use the group JID as the chat and the sender's full JID as the participant.

| Operation | Identifier |
| --- | --- |
| Chat actions, receipts, history sync and unavailable message requests | Use the full chat JID. Phone digits remain supported for direct chats. Receipt fields `ChatPhone` and `SenderPhone` take precedence over `Chat` and `Sender`. |
| Local history and pagination | Reuse the exact `chat_jid` from the index or conversation list. Different JIDs can have separate histories. |
| Explicit mentions | With `MentionedJID: ["456@lid"]`, visible text `@456` addresses that LID once. A standalone numeric mention without an explicit JID keeps its phone behavior. |
| `POST /user/block` and `POST /user/unblock` | Supply either `Phone` or `JID`. A LID works without a cached phone. The response `JID` identifies the requested account in the same namespace. |
| `GET /user/lid/{jid}` or stdio `user.lid` with `params.jid` | A phone lookup returns `data.jid` and `data.lid` over HTTP. An explicit LID returns that LID in both fields without verifying account existence. A missing mapping returns 404, invalid input 400 and storage failures 500. |
| `POST /user/check` and `POST /session/pairphone` | These operations require phone numbers. An explicit LID returns 400. For user information by LID use `POST /user/info`. |

In API-generated send events, treat `Info.RecipientAlt` as optional. When sending to a LID, WuzAPI only includes a phone if the request supplied that number and its mapping matches the destination. An explicit LID never triggers a reverse lookup for this field.

## Admin Endpoints (User Management)

The following admin-only endpoints are used to manage users in the system. All require the Authorization header with the admin token (WUZAPI_ADMIN_TOKEN).


## List All Users

*GET /admin/users*

Returns a list of registered users.

Example Request:
```
curl -s -X GET -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' http://localhost:8080/admin/users
```

Response:

```json
[
  {
    "id": 1,
    "name": "admin",
    "token": "H4Zbhwr72PBrtKdTIgS",
    "webhook": "https://example.com/webhook",
    "jid": "5491155553934@s.whatsapp.net",
    "qrcode": "",
    "connected": true,
    "expiration": 0,
    "events": "Message,ReadReceipt"
  }
]
```

## Add User

*POST /admin/users*

Adds a new user. A token must contain a non-whitespace value. Leading and trailing whitespace is removed on creation and token edits. New and replacement tokens must be valid UTF-8 without NUL and at most 1024 bytes after trimming. Invalid values return `400`. Existing longer tokens remain usable. Tokens are unique across all users: a duplicate token returns `409 Conflict`, including concurrent requests. Blank credentials return `401 Unauthorized` on user endpoints even when a legacy database/cache entry exists.

Example Request:
```
curl -s -X POST -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' -H 'Content-Type: application/json' --data '{"name":"usuario2","token":"token2","webhook":"https://example.com/webhook2","events":"Message,ReadReceipt"}' http://localhost:8080/admin/users
```

Response:

```json
{
  "id": 2
}
```
## User Creation with Optional Proxy and S3 Configuration

You can create a user with optional proxy and S3 storage configuration. All fields are optional and backward compatible. If you do not provide these fields, the user will be created with default settings.

### Example Payload

```json
{
  "name": "test_user",
  "token": "user_token",
  "proxyConfig": {
    "enabled": true,
    "proxyURL": "socks5://user:pass@host:port"
  },
  "s3Config": {
    "enabled": true,
    "endpoint": "https://s3.amazonaws.com",
    "region": "us-east-1",
    "bucket": "my-bucket",
    "accessKey": "AKIAIOSFODNN7EXAMPLE",
    "secretKey": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
    "pathStyle": false,
    "publicURL": "https://cdn.yoursite.com",
    "mediaDelivery": "both",
    "retentionDays": 30
  }
}
```

- `proxyConfig` (object, optional):
  - `enabled` (boolean): Enable proxy for this user.
  - `proxyURL` (string): Proxy URL (e.g., `socks5://user:pass@host:port`).
- `s3Config` (object, optional):
  - `enabled` (boolean): Enable S3 storage for this user.
  - `endpoint` (string): S3 endpoint URL.
  - `region` (string): S3 region.
  - `bucket` (string): S3 bucket name.
  - `accessKey` (string): S3 access key.
  - `secretKey` (string): S3 secret key.
  - `pathStyle` (boolean): Use path style addressing. Defaults to `true`.
  - `publicURL` (string): Public URL for accessing files.
  - `mediaDelivery` (string): Media delivery type (`base64`, `s3`, or `both`). An omitted or empty value defaults to `base64`.
  - `retentionDays` (integer): Defaults to 30 days. Set to `0` for no expiration.

If you omit `proxyConfig` or `s3Config`, the user will be created without proxy or S3 integration, maintaining full backward compatibility.

## Edit User

`PUT /admin/users/{id}` applies a partial admin update. Omit `token` to keep it
unchanged; a nonempty token value is trimmed and must not consist only of
whitespace. Replacement tokens follow the same byte limit and format as new tokens. Reusing another user's token returns `409 Conflict`, and none of the
other requested fields are applied. Keeping the user's own token is allowed.
A successful token rotation invalidates the account's cached credentials, so the
previous token is rejected immediately on subsequent requests.

The SQLite/PostgreSQL unique index enforces this across concurrent creation and
edit requests. See [upgrade handling for existing duplicate tokens](README.md#user-token-uniqueness-upgrade).

## Delete User

All deletion endpoints require the admin token in the `Authorization` header.

| Endpoint | Behavior |
| --- | --- |
| `DELETE /admin/users/{id}` | Removes the user, disappearing-chat settings and cached credentials. Preserves message history, files and device credentials. Does not stop the session. |
| `DELETE /admin/users/{id}/full` | Stops the session, attempts remote logout, safely deletes its identified device credentials, and removes the user, history, memory state and local/S3 files. |
| `DELETE /admin/users/{id}/preserve-devices` | Stops the session and removes the user, history, memory state and local/S3 files, preserving all WhatsApp device credentials without remote logout. |

A missing user returns `404` and leaves retained history and settings intact.
For `/full` and `/preserve-devices`, an S3 cleanup failure after deletion returns
`200` with `success: true` and a message in `data.warning` (`result.warning` in stdio).
Some S3 objects may require manual cleanup.

### Full deletion and ambiguous devices

If `device_jid` is empty and several stored devices match the account, full deletion returns HTTP `409` and retains the user and devices:

```json
{"code":409,"success":false,"error_code":"ambiguous_device_ownership","error":"could not safely remove device credentials; user retained"}
```

The administrator can explicitly choose the recovery endpoint below. Never select an arbitrary device or delete all devices sharing the phone number.

### Delete an instance while preserving devices

```bash
curl -s -X DELETE -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' \
  http://localhost:8080/admin/users/INSTANCE_ID/preserve-devices
```

No request body is required. Calling this endpoint explicitly opts into preserving credentials; it is available even without a previous failed full deletion.

```json
{
  "code": 200,
  "success": true,
  "data": {"id": "INSTANCE_ID", "name": "example", "jid": "", "devices_preserved": true},
  "details": "user instance removed; WhatsApp credentials preserved and devices remain linked to the phone"
}
```

The operation blocks new connections while stopping the session. If shutdown exceeds the timeout or another deletion is in progress, it returns `409` and retains the user. It returns `404` for an unknown user, `401` for invalid admin authentication, and `500` for database errors. Local/S3 file cleanup errors are logged on a best-effort basis, as with full deletion; success does not guarantee every file was removed.

This permanently removes application data but does **not** unlink devices from the phone. Unowned credentials remain stored; orphaned credential cleanup is a separate administrative task. To use the number again, create a new instance and pair it by QR or pairing code so its exact device ownership is recorded.

Stdio equivalent (one JSON-RPC request per line):

```json
{"jsonrpc":"2.0","id":"recovery-1","method":"admin.users.delete.preserve_devices","params":{"userId":"INSTANCE_ID","adminToken":"ADMIN_TOKEN"}}
```

The simple and full deletion methods remain `admin.users.delete` and `admin.users.delete.full`.

---

## Set Proxy

*POST /session/proxy*

Disconnect the session before changing proxy settings. To configure a new proxy, send `enable: true` and a full HTTP or SOCKS5 `proxy_url`. To disable it and release the pool slot, send `{"enable":false}`.

To change only webhook routing, keep the URL out of the request.

```json
{"enable":true,"webhook_use_proxy":false}
```

This keeps the configured URL, credentials and pool assignment. An omitted or empty URL requires an existing proxy. Omitting `webhook_use_proxy` preserves its current setting.

`GET /session/status` and `POST /session/proxy` mask passwords as `xxxxx`. This marker is reserved. A masked URL matching the current proxy keeps the existing settings. A stale masked URL returns HTTP 400.

## Proxy Pool

The proxy pool lets an admin register proxies that are handed out automatically to sessions that have no proxy of their own. Each proxy carries at most `max_devices` sessions.

* When a session calls [/session/connect](#user-content-connect) without a proxy, it is assigned the least-loaded enabled pool proxy that still has capacity. The choice is saved on the user (`proxy_url` and `proxy_pool_id`) and reused on every later connect, so a number keeps its IP.
* If the pool has enabled proxies but all of them are full, connect fails with `503` instead of connecting through the host IP. Set `WUZAPI_PROXY_POOL_FALLBACK=direct` to connect without a proxy instead (nothing is saved, so the next connect tries the pool again).
* Users with an explicit proxy (`proxyConfig` on create/edit, or [/session/proxy](#user-content-set-proxy)) are never touched by the pool. Setting or disabling an explicit proxy releases any pool slot the user held.
* With an empty pool (or only disabled entries), behavior is unchanged.
* Proxy passwords are masked in pool responses.

### List Proxy Pool

*GET /admin/proxy-pool*

```
curl -s -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' http://localhost:8080/admin/proxy-pool
```

```json
{
  "code": 200,
  "data": [
    {
      "id": "8b1171837e3035ecbe793409fb58baf2",
      "label": "residential-1",
      "proxy_url": "socks5://user:xxxxx@203.0.113.10:1080",
      "max_devices": 2,
      "enabled": true,
      "assigned_count": 1
    }
  ],
  "success": true
}
```

### Add Proxy to Pool

*POST /admin/proxy-pool*

`proxy_url` must be `http://` or `socks5://`. `max_devices` defaults to 1 and `enabled` to true.

```
curl -s -X POST -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' -H 'Content-Type: application/json' --data '{"label":"residential-1","proxy_url":"socks5://user:pass@203.0.113.10:1080","max_devices":2}' http://localhost:8080/admin/proxy-pool
```

### Edit Proxy in Pool

*PUT /admin/proxy-pool/{id}*

All fields are optional. Disabling an entry stops new assignments but keeps existing ones. `max_devices` cannot be set below the current `assigned_count`. Changing `proxy_url` also updates every session assigned to the entry; the new address is used on their next connect.

```
curl -s -X PUT -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' -H 'Content-Type: application/json' --data '{"max_devices":3,"enabled":false}' http://localhost:8080/admin/proxy-pool/8b1171837e3035ecbe793409fb58baf2
```

### Delete Proxy from Pool

*DELETE /admin/proxy-pool/{id}*

Returns `409` while sessions are still assigned to the proxy; release them first.

```
curl -s -X DELETE -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' http://localhost:8080/admin/proxy-pool/8b1171837e3035ecbe793409fb58baf2
```

### Release a User's Pool Proxy

*POST /admin/users/{id}/proxy-pool/release*

Frees the pool slot held by a disconnected session and clears its proxy. On its next connect the session is assigned a pool proxy again.

Returns `409` while the session is starting, pairing, reconnecting, or shutting down. Disconnect the session and wait for shutdown to complete before releasing its slot. Changing a pool-assigned user's explicit proxy also requires shutdown to finish.

```
curl -s -X POST -H 'Authorization: {{WUZAPI_ADMIN_TOKEN}}' http://localhost:8080/admin/users/4e4942c7dee1deef99ab8fd9f7350de5/proxy-pool/release
```

---

## Webhook

For production sessions, keep the events you already use and add these alerts
with [the webhook update example](README.md#production-session-alerts).
`All` includes all three. Subscribing only to `Message` excludes them.

* `AccountReachoutTimelock` reports a WhatsApp outreach restriction. The event
  may include `enforcement_type`, `is_active` and `time_enforcement_ends`.
  Pause outreach when active. Delivery before logout is not guaranteed.
* `StreamReplaced` indicates another connection replaced this stream.
  Check whether multiple instances are using the same session.
* `LoggedOut` indicates the session ended. Stop automatic send retries and
  check `GET /session/status` before reconnecting or pairing again.

The following _webhook_ endpoints are used to get or set the webhook that will be called whenever a message or event is received. Available event types are:

* Message
* Archive
* Pin
* Mute
* Star
* DeleteChat
* ClearChat
* MarkChatAsRead
* DeleteForMe
* Contact
* PushName
* BusinessName
* SendMessage (message sent through the API, delivered with `source: "api"`)
* ReadReceipt
* HistorySync
* ChatPresence

Changes to chats, messages and contacts are delivered as their own event types: `Star`, `LabelEdit`, `LabelAssociationChat`, `LabelAssociationMessage`, `MarkChatAsRead`, `DeleteForMe`, `DeleteChat`, `ClearChat`, `Archive`, `Pin`, `Mute`, `Contact` and `PushName`. A vote on a poll is also delivered as `PollVote`, with the same `pollCreationMsgID`, `selectedOptions` and `selectedHashesB64` as the `pollVote` field of the `Message` event, so a session that does not subscribe to `Message` still receives votes. A rejected call is delivered as `CallReject`. Subscribe to them by name, or with `All`.


### Chat and contact change events

Subscribe to individual event names or `All` to receive changes made from other
linked devices. The existing `All` subscription includes these new types:

| Type | Change |
| --- | --- |
| `Archive` | Chat archived or unarchived |
| `Pin` | Chat pinned or unpinned |
| `Mute` | Chat mute settings changed |
| `Star` | Message starred or unstarred |
| `DeleteChat` | Chat deleted on another device |
| `ClearChat` | Chat cleared on another device |
| `MarkChatAsRead` | Chat marked read or unread |
| `DeleteForMe` | Message deleted only for this account |
| `Contact` | Saved contact details changed |
| `PushName` | Sender's display name changed |
| `BusinessName` | Sender's verified business name changed |

The usual envelope contains `type` and the original whatsmeow object in `event`.
For chat actions, inspect `event.Action`; `Star` and `DeleteForMe` identify the
message with `event.ChatJID` and `event.MessageID`. These notifications use the
existing subscription and delivery pipeline for user/global webhooks, RabbitMQ,
and stdio notifications. No new HTTP or JSON-RPC request method is needed.

Chat/contact app-state events marked `FromFullSync: true` are skipped, so these
notifications describe incremental changes rather than an initial-state snapshot.
`PushName` and `BusinessName` do not have a full-sync marker in the pinned library.
`WUZAPI_IGNORE_GROUP_EVENTS=true` also filters these new events for group chats,
including name changes originating from group messages.

With `WUZAPI_SKIP_CONTACTS=true`, whatsmeow does not generate the usual `PushName`
and `BusinessName` notifications because its contact store reports no persisted
name change. Live `Contact` and chat-setting events can still be forwarded: that
option controls storage and does not redact event delivery. Receiving a deletion
or clear notification does not itself delete WuzAPI's stored local history.

## Sets webhook

Configures the webhook to be called using POST whenever a subscribed event occurs.

Endpoint: _/webhook_

Method: **POST**


```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"webhookURL":"https://some.server/webhook"}' http://localhost:8080/webhook
```
Response:

```json
{ 
  "code": 200, 
  "data": { 
    "webhook": "https://example.net/webhook" 
  }, 
  "success": true 
}
```

---

## Gets webhook

Retrieves the configured webhook and subscribed events.

Endpoint: _/webhook_

Method: **GET**

```
curl -s -X GET -H 'Token: 1234ABCD' http://localhost:8080/webhook
```
Response:
```json
{ 
  "code": 200, 
  "data": { 
    "subscribe": [ "Message" ], 
    "webhook": "https://example.net/webhook" 
  }, 
  "success": true 
}
```

---

## HMAC Configuration

The following _HMAC_ endpoints are used to configure and manage HMAC keys for webhook security. HMAC signatures verify that webhooks are authentic and haven't been tampered with.

### Security Notes:

* HMAC keys must be at least 32 characters long for security
* Once saved, HMAC keys cannot be retrieved or viewed
* All webhooks will include an `x-hmac-signature` header when HMAC is configured
* Webhooks are signed using SHA-256 HMAC

### Signature Generation by Content-Type:

**`application/json`**
* Signed data: Raw JSON request body
* Verification: Use the exact JSON received

**`application/x-www-form-urlencoded`**
* Signed data: URL-encoded form string (`key=value&key2=value2`)
* Verification: Reconstruct the form string from received parameters

**`multipart/form-data`** (file uploads)
* Signed data: JSON representation of form fields (excluding files)
* Verification: Create JSON from non-file form fields

* Always verify signatures before processing webhooks

---

## Configure HMAC Key

Configures HMAC key for webhook signing to verify webhook authenticity.

Endpoint: _/session/hmac/config_

Method: **POST**

**Headers:**

* `Authorization: {user_token}`
* `Content-Type: application/json`

**Request Body:**

```json
{
  "hmac_key": "your_hmac_key_minimum_32_characters_long_here"
}
```

**Example Request:**

```
curl -s -X POST -H 'Authorization: 1234ABCD' -H 'Content-Type: application/json' --data '{"hmac_key":"your_hmac_key_minimum_32_characters_long_here"}' http://localhost:8080/session/hmac/config
```

**Response:**

```json
{
  "code": 200,
  "data": {
    "Details": "HMAC configuration saved successfully"
  },
  "success": true
}
```

**Error Responses:**

* `400 Bad Request`: HMAC key less than 32 characters
* `500 Internal Server Error`: Failed to save configuration

---

## Get HMAC Configuration Status

Retrieves HMAC configuration status (does not return the actual key for security reasons).

Endpoint: _/session/hmac/config_

Method: **GET**

**Headers:**

* `Authorization: {user_token}`

**Example Request:**

```
curl -s -X GET -H 'Authorization: 1234ABCD' http://localhost:8080/session/hmac/config
```

**Response:**

```json
{
  "hmac_key": "***"
}
```

---

## Delete HMAC Configuration

Removes HMAC configuration and disables webhook signing.

Endpoint: _/session/hmac/config_

Method: **DELETE**

**Headers:**

* `Authorization: {user_token}`

**Example Request:**

```
curl -s -X DELETE -H 'Authorization: 1234ABCD' http://localhost:8080/session/hmac/config
```

**Response:**

```json
{
  "code": 200,
  "data": {
    "Details": "HMAC configuration deleted successfully"
  },
  "success": true
}
```

---

## Session

The following _session_ endpoints are used to start a session to Whatsapp servers in order to send and receive messages

## Connect  

Connects to Whatsapp servers. If is there no existing session it will initiate a QR scan that can be retrieved via the [/session/qr](#user-content-gets-qr-code) endpoint. 
You can subscribe to different types of messages so they are POSTED to your configured webhook. 
Available message types to subscribe to are: 

* Message
* Archive
* Pin
* Mute
* Star
* DeleteChat
* ClearChat
* MarkChatAsRead
* DeleteForMe
* Contact
* PushName
* BusinessName
* ReadReceipt
* HistorySync
* ChatPresence

Label snapshot events marked `FromFullSync` are skipped, and label associations to group chats respect `WUZAPI_IGNORE_GROUP_EVENTS`.

The chat, message and contact state events listed in the [Webhook](#webhook) section (`Star`, `Pin`, `Archive` and the others) can be subscribed to the same way.

If the session has no proxy and the [proxy pool](#user-content-proxy-pool) is in use, a pool proxy is assigned before connecting. If every pool proxy is at capacity, the request fails with `503` (or connects without a proxy when `WUZAPI_PROXY_POOL_FALLBACK=direct`).

If you set Immediate to false, the action will wait 10 seconds to verify a successful login. If Immediate is not set or set to true, it will return immedialty, but you will have to check shortly after the /session/status as your session might be disconnected shortly after started if the session was terminated previously via the phone/device.

Endpoint: _/session/connect_

Method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Subscribe":["Message"],"Immediate":false}' http://localhost:8080/session/connect 
```

Response:

```json
{
  "code": 200,
  "data": {
    "details": "Connected!",
    "events": "Message",
    "jid": "5491155554444.0:52@s.whatsapp.net",
    "webhook": "http://some.site/webhook?token=123456"
  },
  "success": true
}
```

---

## Disconnect

Disconnects from Whatsapp servers, keeping the session active. This means that if you /session/connect again, it will
reuse the session and won't require a QR code rescan.

Event subscriptions are **preserved by default**. Pass `clear=true` to also reset them on disconnect.

Endpoint: _/session/disconnect_

Method: **POST**

Query parameters:

* `clear` (optional, boolean): if `true`, clears the user's event subscriptions on disconnect. Defaults to `false` (subscriptions preserved).


```
curl -s -X POST -H 'Token: 1234ABCD' http://localhost:8080/session/disconnect 
```

Response: 

```json
{
  "code": 200,
  "data": {
    "Details": "Disconnected"
  },
  "success": true
}
```

---

## Logout

Disconnects from whatsapp websocket *and* finishes the session (so it will be required to scan a  QR code the next time a connection is initiated)

Endpoint: _/session/logout_

Method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' http://localhost:8080/session/logout 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Logged out"
  },
  "success": true
}

```

---

## Status

Retrieve status (`connected` means the websocket connection is established; `loggedIn` means the session is authenticated and ready to receive/send messages)

If its not logged in, you can use the [/session/qr](#user-content-gets-qr-code) endpoint to get the QR code to scan

Endpoint: _/session/status_

Method: **GET**

```
curl -s -H 'Token: 1234ABCD' http://localhost:8080/session/status 
```

Response:

```json
{
  "code": 200,
  "data": {
    "connected": true,
    "loggedIn": true
  },
  "success": true
}

```

Staged startup connect: while a session waits for its turn ([`WUZAPI_STARTUP_CONNECT_GAP`](README.md#staged-startup-connect)), the response also carries `startupPending: true` and `startupConnectAt`, an RFC3339 estimate of when the session connects. Both fields are absent for every other session. The `/admin/users` rows carry them too. The pending list is ready before the background loop starts. A successful manual reservation removes that turn permanently, even if the session disconnects before its scheduled time.

---

## Reset app state collections

Last resort for app state collections whose server snapshot never verifies (for
example `mismatching LTHash` or `mismatching content MAC`) and that the primary
device does not repair when asked for a fresh copy (see "App state recovery" in
the README), so every write to them (`/chat/archive`, `/chat/unread`,
`/chat/mute`, pins, labels) keeps failing with `409 conflict`. It sends
whatsmeow's fatal app state exception notification to the primary device, which
resets the given collections.

**This logs out every linked device of the account, including this session.
Each one must be linked again afterwards.** It is never sent automatically.

Endpoint: _/session/appstate/reset_ (stdio `session.appstate.reset`)

Method: **POST**

* `Collections` (required): one or more of `critical_block`,
  `critical_unblock_low`, `regular_high`, `regular`, `regular_low`. Duplicates
  are ignored; an unknown name returns `400` with the valid names.
* `Confirm` (required): must be `true`, otherwise `400`.

The session must be connected and logged in (`500` otherwise). Unknown fields
and trailing JSON are rejected.

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Collections":["regular_low"],"Confirm":true}' http://localhost:8080/session/appstate/reset
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "App state reset requested; the primary device will log out all linked devices",
    "Id": "3EB0C767D0D1A6F4FD29",
    "Collections": ["regular_low"]
  },
  "success": true
}
```

There is no other response: the primary device answers by logging out the
linked devices.

---

## Passkey pairing

Use the session token for all three endpoints. Treat the challenge, response and confirmation code as private pairing data.

1. Read `GET /session/passkey-status`. When `passkeyPending` is true, use `publicKey` for the WebAuthn request.
2. Send the authenticator result in the `response` field of `POST /session/passkey-response`. A successful response starts the next phase. Wait for WhatsApp before confirming.
3. Poll `GET /session/passkey-status` or wait for the `PasskeyConfirmation` webhook. If `loggedIn` becomes true without a code, pairing completed automatically.
4. When status includes `confirmationCode`, show it to the user. Only after the user verifies the match on their phone, call `POST /session/passkey-confirm` with that value in the JSON field `code`. Existing clients can still omit the body. A stale code or an out-of-phase call returns HTTP 400. Wait for `loggedIn` to become true.

During manual confirmation, `passkeyPending` is false and `GET /session/status` reports `passkeyConfirmationPending`. Do not repeat the WebAuthn response.

## Gets QR code  

Retrieves QR code, session must be connected to Whatsapp servers and logged in must be false in order for the QR code to be generated. The generated code
will be returned encoded in base64 embedded format.

Endpoint: _/session/qr_

Method: **GET**

```
curl -s -H 'Token: 1234ABCD' http://localhost:8080/session/qr
```
Response:
```json
{ 
  "code": 200, 
  "data": { 
    "QRCode": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAQAAAAEAAQMAAABmvDolAAAABlBMVEX///8AAABVwtN+AAAEw0lEQVR42uyZ..." 
  }, 
  "success": true 
}
```

---

## User

The following _user_ endpoints are used to gather information about Whatsapp users.

## Gets user details

The `Phone` array accepts numbers with an optional leading `+` and explicit user
JIDs such as `12345@s.whatsapp.net` and `12345@lid`. An invalid entry rejects
the entire request with `400` before any lookup.

Endpoint: _/user/info_

Method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":["5491155554445","5491155554444"]}' http://localhost:8080/user/info 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Users": {
      "5491155554445@s.whatsapp.net": {
        "Devices": [],
        "PictureID": "",
        "Status": "",
        "VerifiedName": null
      },
      "5491155554444@s.whatsapp.net": {
        "Devices": [
          "5491155554444.0:0@s.whatsapp.net",
          "5491155554444.0:11@s.whatsapp.net"
        ],
        "PictureID": "",
        "Status": "",
        "VerifiedName": {
          "Certificate": {
            "details": "CP7t782FIRIGc21iOndeshIghUcml4b2NvbQ==",
            "signature": "e35Fd320dccNmaBdNw+Yqtz1Q5545XpT9PpSlntqwaXpj1boOrQUnq9TNhYzGtgPWznTjRl7kHEBQ=="
          },
          "Details": {
            "issuer": "smb:wa",
            "serial": 23810327841439764000,
            "verifiedName": "Great Company"
          }
        }
      }
    }
  },
  "success": true
}
```

---

## Temporary phone lookup for legacy integrations

**Temporary compatibility endpoint.** WhatsApp may stop supplying phone numbers. This endpoint may be deprecated or removed. Store full LIDs and support replies using the original chat JID even when no phone is available.

Use `GET /user/pn/{lid}` with a user token and a full numeric LID. The lookup is local. It requires a live message in the current session with a primary LID and its corresponding phone JID in WhatsApp metadata. A mapping learned only by another session or present only in the shared store is insufficient. The stored mapping must still agree.

Each client keeps up to 4,096 such pairs in memory, evicting the oldest inserted pair first. Restarting the service, replacing the client, logging out or pairing again discards these observations. No message history setting is required.

```bash
curl -H "token: $USER_TOKEN" 'http://localhost:8080/user/pn/456@lid'
```

```json
{"code":200,"success":true,"data":{"lid":"456@lid","pn":"123@s.whatsapp.net"}}
```

The equivalent stdio request returns the same two fields under `result`.

```json
{"jsonrpc":"2.0","id":"lookup","method":"user.pn","params":{"token":"YOUR_USER_TOKEN","lid":"456@lid"}}
```

Invalid identifiers return 400. Missing or invalid tokens return 401. A 404 means the phone is unavailable to this session and says nothing about account existence. Session or storage failures return 500.

---

## Checks Users

Checks if phone numbers are registered as Whatsapp users

Endpoint: _/user/check_

Method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":["5491155554445","5491155554444"]}' http://localhost:8080/user/check
```

Response:

```json
{
  "code": 200,
  "data": {
    "Users": [
      {
        "IsInWhatsapp": true,
        "JID": "5491155554445@s.whatsapp.net",
        "Query": "5491155554445",
        "VerifiedName": "Company Name"
      },
      {
        "IsInWhatsapp": false,
        "JID": "5491155554444@s.whatsapp.net",
        "Query": "5491155554444",
        "VerifiedName": ""
      }
    ]
  },
  "success": true
}
```

---

## Gets Avatar

Gets information about users profile pictures on WhatsApp, either a thumbnail (Preview=true) or full picture.

Endpoint: _/user/avatar_

Method: **GET**

```
curl -s -X GET -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554445","Preview":true]}' http://localhost:8080/user/avatar
```

Response:

```json
{
  "URL": "https://pps.whatsapp.net/v/t61.24694-24/227295214_112447507729487_4643695328050510566_n.jpg?stp=dst-jpg_s96x96&ccb=11-4&oh=ja432434a91e8f41d86d341bx889c217&oe=543222A4",
  "ID": "1645308319",
  "Type": "preview",
  "DirectPath": "/v/t61.24694-24/227295214_112447507729487_4643695328050510566_n.jpg?stp=dst-jpg_s96x96&ccb=11-4&oh=ja432434a91e8f41d86d341ba889c217&oe=543222A4"
}
```

---

## Gets all contacts

Gets all contacts for the account. Returns an empty contact map (`{}` in the response data) when the server runs with `WUZAPI_SKIP_CONTACTS=true` or `-skipcontacts`. Existing stored rows are not deleted. This option also affects the recipient list for `status@broadcast` when WhatsApp status privacy uses all contacts or an exclusion list; a successful send can reach only the linked account. See [Contact data minimization](README.md#contact-data-minimization) for details.

Endpoint: _/user/contacts_

Method: **GET**

```
curl -s -X GET -H 'Token: 1234ABCD' http://localhost:8080/user/contacts
```

Response:

```json
{
  "code": 200,
  "data": {
    "5491122223333@s.whatsapp.net": {
      "BusinessName": "",
      "FirstName": "",
      "Found": true,
      "FullName": "",
      "PushName": "FOP2"
    },
    "549113334444@s.whatsapp.net": {
      "BusinessName": "",
      "FirstName": "",
      "Found": true,
      "FullName": "",
      "PushName": "Asternic"
    }
  }
}
```

---

## Get Privacy Settings

Returns the account's current privacy settings.

Endpoint: _/user/privacy_

Method: **GET**

```
curl -s -X GET -H 'Token: 1234ABCD' http://localhost:8080/user/privacy
```

Response:

```json
{
  "code": 200,
  "data": {
    "GroupAdd": "contacts",
    "LastSeen": "all",
    "Status": "contacts",
    "Profile": "all",
    "ReadReceipts": "all",
    "CallAdd": "all",
    "Online": "all",
    "Messages": "all",
    "Defense": "off",
    "Stickers": "contacts"
  },
  "success": true
}
```

---

## Set Privacy Setting

Updates a single privacy setting.

Endpoint: _/user/privacy_

Method: **POST**

Valid `Name` / `Value` combinations:

| Name | Valid values |
|------|--------------|
| `groupadd`, `last`, `status`, `profile` | `all`, `contacts`, `contact_blacklist`, `none` |
| `readreceipts` | `all`, `none` |
| `online` | `all`, `match_last_seen` |
| `calladd` | `all`, `known` |

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Name":"last","Value":"contacts"}' http://localhost:8080/user/privacy
```

Response:

```json
{
  "code": 200,
  "data": {
    "LastSeen": "contacts"
  },
  "success": true
}
```

---

## Block User

Blocks a WhatsApp user and returns the updated blocklist.

Endpoint: _/user/block_

Method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554445"}' http://localhost:8080/user/block
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "User blocked",
    "JID": "5491155554445@s.whatsapp.net",
    "Blocklist": [
      "5491155554445@s.whatsapp.net"
    ],
    "DHash": "1234567890"
  },
  "success": true
}
```

---

## Unblock User

Unblocks a WhatsApp user and returns the updated blocklist.

Endpoint: _/user/unblock_

Method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554445"}' http://localhost:8080/user/unblock
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "User unblocked",
    "JID": "5491155554445@s.whatsapp.net",
    "Blocklist": [],
    "DHash": "1234567891"
  },
  "success": true
}
```

---

## Get Blocklist

Returns the list of WhatsApp users currently blocked by the session.

Endpoint: _/user/blocklist_

Method: **GET**

```
curl -s -X GET -H 'Token: 1234ABCD' http://localhost:8080/user/blocklist
```

Response:

```json
{
  "code": 200,
  "data": {
    "Blocklist": [
      "5491155554445@s.whatsapp.net"
    ],
    "DHash": "1234567890"
  },
  "success": true
}
```

---


# Chat

Chat endpoints support sending, deleting and editing messages, read receipts, and presence.

When history is enabled, reactions (`/chat/react`), edits (`/chat/send/edit`) and
deletes (`/chat/delete`) sent through the API are stored in `message_history`
like received ones: a separate row with its own `message_id`, `sender_jid` `me`
and `message_type` `reaction`, `edit` or `delete`. Reactions and edits keep the
target's ID in `quoted_message_id`, deletes in `text_content`. Removing a reaction
through the API stores a `reaction` row with an empty `text_content`.
Newsletter edits and deletes use a generated local history `message_id`, because
WhatsApp reuses the original message's ID for these actions. The target fields
and endpoint responses remain the same.

## Delete a message

*POST /chat/delete*

`Phone` identifies the chat and `Id` identifies the original message. Omit the
optional `SenderJID`, or send an empty string, to delete your own message:

```json
{
  "Phone": "5491155553934",
  "Id": "AABBCC11223344"
}
```

To delete another participant's message, the connected WhatsApp account must be
an administrator of the group. Use the full group JID as `Phone` and the original
author's JID from the message event as `SenderJID`:

```json
{
  "Phone": "120363000000000000@g.us",
  "Id": "AABBCC11223344",
  "SenderJID": "5491155553935@s.whatsapp.net"
}
```

`SenderJID` accepts numeric phone-number JIDs (`@s.whatsapp.net`) and LIDs
(`@lid`). Legacy `@c.us` is normalized to `@s.whatsapp.net`. Valid device/agent
suffixes are removed. PN and LID are not automatically interconverted: use the
identity provided by the original message. Supplying the account's own PN or LID
also deletes an own message, including in a direct chat, without requiring group
administrator privileges.

Incomplete JIDs, bare numbers, whitespace, invalid device/agent suffixes, multiple
`@` signs, and group/broadcast/newsletter sender JIDs return HTTP `400`. Specifying
another sender outside a group also returns `400`. WhatsApp enforces the actual
deletion permissions and applicable restrictions; local validation does not grant
administrator privileges.

A successful request retains the existing response format:

```json
{
  "code": 200,
  "data": {
    "Details": "Deleted",
    "Timestamp": 1700000000,
    "Id": "AABBCC11223344"
  },
  "success": true
}
```

In stdio mode, the same fields are supported by `chat.delete`, alongside the
session's `token`:

```json
{"jsonrpc":"2.0","id":"delete-1","method":"chat.delete","params":{"token":"YOUR_USER_TOKEN","Phone":"120363000000000000@g.us","Id":"AABBCC11223344","SenderJID":"987654321@lid"}}
```


## Send Raw Message

Endpoint: _/chat/send/raw_ (POST; user token required). Stdio method: `chat.send.raw`.

Send a WhatsApp protobuf message as JSON. Experimental: unknown protobuf fields and empty messages are rejected. Internal protocolMessage, senderKeyDistributionMessage, fastRatchetKeySenderKeyDistributionMessage, and deviceSentMessage fields are rejected at any nesting level; use dedicated API operations for edits and revokes. Other recognized protobuf content is passed through without type-specific validation; WhatsApp acceptance and rendering are not guaranteed. Successful sends are saved when history is enabled and publish the standard sent-message event to RabbitMQ when configured.

`Phone` (required destination), `Message` (required protobuf JSON object), and `Id` (optional message ID).

A successful response contains `Details`, `Id`, and `Timestamp`.

## Send Text Message

Sends a text message or reply. For replies, ContextInfo data should be completed with the StanzaID (ID of the message we are replying to), and Participant (user JID we are replying to). If ID is 
ommited, a random message ID will be generated.

Endpoint: _/chat/send/text_

Method: **POST**

Example sending a new message:

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Body":"Hellow Meow", "Id": "90B2F8B13FAC8A9CF6B06E99C7834DC5"}' http://localhost:8080/chat/send/text
```

Example sending a new message with link preview
```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Body":"Check my site? https://example.com", "Id": "90B2F8B13FAC8A9CF6B06E99C7834DC5","LinkPreview": true}' http://localhost:8080/chat/send/text
```

Example sending a link preview built from another URL (the card shows the Open Graph tags of `LinkPreviewURL`, but still points to the first link in `Body`; must be https, otherwise the link in `Body` is used)
```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Body":"Offer https://example.com/short-link","LinkPreview": true,"LinkPreviewURL":"https://example.com/preview"}' http://localhost:8080/chat/send/text
```

Example replying to some message:

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Body":"Ditto","ContextInfo":{"StanzaId":"AA3DSE28UDJES3","Participant":"5491155553935@s.whatsapp.net"}}' http://localhost:8080/chat/send/text
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Sent",
    "Id": "90B2F8B13FAC8A9CF6B06E99C7834DC5",
    "Timestamp": "2022-04-20T12:49:08-03:00"
  },
  "success": true
}
```

---

## Send Carousel Message

*POST /chat/send/carousel* — stdio: `chat.send.carousel`

Sends one native horizontal carousel to a direct phone-number or LID chat.
Each card contains an image, body text and buttons. Groups, broadcasts,
newsletters and bots are not supported by this endpoint.

Send the user token in the `Token` header:

```sh
curl -X POST http://localhost:8080/chat/send/carousel \
  -H 'Token: YOUR_USER_TOKEN' -H 'Content-Type: application/json' \
  --data @carousel.json
```

Example `carousel.json` (replace the image URLs with your own):

```json
{
  "Phone": "15555550100",
  "Id": "carousel-example-1",
  "Body": "Choose a destination",
  "Cards": [
    {
      "Body": "Summit",
      "Image": "https://example.com/summit.jpg",
      "Buttons": [{"type": "reply", "title": "Choose", "id": "summit"}]
    },
    {
      "Body": "Coast",
      "Image": "https://example.com/coast.png",
      "Buttons": [{"type": "cta_url", "title": "Details", "url": "https://example.com/coast"}]
    }
  ]
}
```

Supported input limits (application limits, not WhatsApp delivery guarantees):

| Field | Supported values |
| --- | --- |
| `Phone` | Bare phone number or direct `@s.whatsapp.net` / `@lid` JID; existing cached PN/LID resolution applies |
| `Id` | Optional; generated when omitted. At most 128 printable ASCII bytes, without whitespace |
| `Body` | 1–1,024 characters, not only whitespace |
| `Cards` | 2–10 ordered entries |
| Card `Body` | 1–160 characters, not only whitespace |
| Card `Image` | JPEG/PNG data URL or HTTP(S) URL; 16 MiB total decoded/source image bytes per request, at most 4,096 pixels per side and 16 megapixels |
| Card `Buttons` | 1–3 per card; `title` is 1–20 characters without controls |
| `reply` button | Default when type is omitted or empty; explicit `id` of 1–200 characters without controls, unique across all cards |
| `cta_url` button | Absolute HTTP(S) `url`, at most 2,048 bytes, without credentials, controls or whitespace |
| `cta_call` button | `phone_number`: 6–15 digits with an optional leading `+` |

Use only the action fields for the selected button type. Unsupported fields,
actions and trailing JSON are rejected; cards and button labels are never
silently dropped or truncated. The HTTP JSON body is limited to 24 MiB.
Stdio retains its existing 512-KiB line limit, so prefer image URLs there.

All cards and image contents are validated before uploading any image. If an
upload fails, no final message is sent, although earlier media uploads may
already exist. Success creates one outgoing history entry (when history is
enabled) and one sent-message event containing the full carousel.

Input errors return 400, oversized JSON returns 413, and local IO/upload
failures return 500 with a card-scoped error. Canceled or expired preparation
returns 503/504. An upload failure says `message not sent`; only errors after
dispatch say `delivery unconfirmed`. Never treat those two outcomes as equivalent.

The response uses the ordinary send envelope:

```json
{"code":200,"data":{"Details":"Sent","Timestamp":1700000000,"Id":"carousel-example-1"},"success":true}
```

**Delivery and retry limitations:** `Sent` means WhatsApp acknowledged the
transport, not that a recipient displayed or read the cards. The pinned
whatsmeow version does not preserve the interactive `AdditionalNodes` when
answering a recipient's retry receipt, so retransmitted carousels may not
render. Client rendering and recovery require real-device verification.

Preparation has a 45-second budget, followed by a detached 60-second dispatch
budget so HTTP cancellation after dispatch does not discard a successful ACK.
These are not an end-to-end latency guarantee: whatsmeow's internal send lock
can remain queued beyond the HTTP write deadline. A timeout or error after
dispatch is ambiguous; the endpoint never automatically replays it. Supply an
`Id` for correlation and reconcile the outcome before another attempt. Reusing
an `Id` does not provide idempotency and does not replace an existing history row.

## Send Audio Message

Sends an Audio message, base64 encoded in embedded format or as an HTTP URL.

When FFmpeg is installed (it is in the Docker image), audio WhatsApp would not play is converted automatically: voice notes (`ptt`, the default) become Ogg/Opus, so browser recordings (WebM from Chrome/Firefox, MP4/AAC from Safari) work as voice notes; regular audio files that are not Ogg/Opus, MP3, AAC/M4A or AMR are converted too. When `Seconds` or `Waveform` are omitted they are filled from the audio, so voice notes show their duration and waveform. Inputs that are already compatible are sent unchanged. Set `"convert": false` to send the bytes as given. With automatic conversion enabled, formats explicitly rejected by the FFprobe allowlist and inputs without an audio stream return HTTP 422. Other probe failures keep the previous behavior.

Endpoint: _/chat/send/audio_

Method: **POST**


```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Audio":"data:audio/ogg;base64,T2dnUw..."}' http://localhost:8080/chat/send/audio
```

## Send Image Message

Sends an Image message. Image must be in png or jpeg and base64 encoded in embedded format. You can optionally specify a text Caption 

Endpoint: _/chat/send/image_

Method: **POST**


```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Caption":"Look at this", "Image":"data:image/jpeg;base64,iVBORw0KGgoAAAANSU..."}' http://localhost:8080/chat/send/image
```

---

## Send Document Message

Sends a Document message. Any mime type can be attached. A FileName must be supplied in the request body. The Document must be passed in base64 embedded format or as an HTTP URL.

The optional MimeType field sets the document type sent to WhatsApp. When omitted, an explicitly declared data URL type or HTTP Content-Type is used. If that type is missing, invalid, `application/octet-stream`, or `binary/octet-stream`, the type is taken from the FileName extension and then from the file contents. A data URL without an explicit type (such as `data:;base64,...`) does not force `text/plain`. An explicit MimeType always takes precedence.

Endpoint: _/chat/send/document_

Method: **POST**


```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","FileName":"hola.txt","Document":"data:application/octet-stream;base64,aG9sYSBxdWUgdGFsCg=="}' http://localhost:8080/chat/send/document
```

---

## Send Video Message

Sends a Video message, base64 encoded in embedded format or as an HTTP URL. You can optionally specify a text Caption and a JpegThumbnail.

When FFmpeg is installed, videos that are not MP4 with H.264 video (and AAC audio, if any) — for example WebM recorded by browsers, MOV or HEVC from phones — are converted to MP4 H.264/AAC (max 1280 px wide). Duration, width and height are filled in, and a thumbnail is generated when JpegThumbnail is omitted. Set `"convert": false` to send the bytes as given. With automatic conversion enabled, formats explicitly rejected by the FFprobe allowlist return HTTP 422.

Endpoint: _/chat/send/video_

Method: **POST**


```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Caption":"Look at this", "Video":"data:image/jpeg;base64,iVBORw0KGgoAAAANSU..."}' http://localhost:8080/chat/send/video
```


---

## Send Sticker Message

Sends a Sticker message. The API accepts:
- **Static stickers**: `image/webp`
- **Animated stickers**: `video/mp4`

The sticker data must be base64 encoded in data URI format (e.g., `data:image/webp;base64,...`).

Endpoint: _/chat/send/sticker_

Method: **POST**


Static WebP sticker:
```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Sticker":"data:image/webp;base64,iVBORw0KGgoAAAANSU..."}' http://localhost:8080/chat/send/sticker
```

Static WebP sticker with pack metadata:
```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{
  "Phone":"5491155554444",
  "Sticker":"data:image/webp;base64,iVBORw0KGgoAAAANSU...",
  "PackId":"com.example.my.pack",
  "PackName":"My Pack",
  "PackPublisher":"Wuzapi",
  "Emojis":["😂","😍","👍","🎉"],
  "PngThumbnail":"data:image/png;base64,iVBORw0KGgoAAAANSU..."
}' http://localhost:8080/chat/send/sticker
```

Animated sticker:
```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Sticker":"data:video/mp4;base64,AAAAIGZ0eXBpc29t..."}' http://localhost:8080/chat/send/sticker
```


---

## Send Location Message

Sends a Location message. Latitude and Longitude must be passed, with an optional Name

Endpoint: _/chat/send/location_

Method: **POST**


```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Latitude":48.858370,"Longitude":2.294481,"Phone":"5491155554444","Name":"Paris"}' http://localhost:8080/chat/send/location
```

---

## Send Contact Message

Sends a Contact message. Both Vcard and Name body parameters are mandatory.

Endpoint: _/chat/send/contact_

Method: **POST**


```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Name":"Casa","Vcard":"BEGIN:VCARD\nVERSION:3.0\nN:Doe;John;;;\nFN:John Doe\nORG:Example.com Inc.;\nTITLE:Imaginary test person\nEMAIL;type=INTERNET;type=WORK;type=pref:johnDoe@example.org\nTEL;type=WORK;type=pref:+1 617 555 1212\nTEL;type=WORK:+1 (617) 555-1234\nTEL;type=CELL:+1 781 555 1212\nTEL;type=HOME:+1 202 555 1212\nitem1.ADR;type=WORK:;;2 Enterprise Avenue;Worktown;NY;01111;USA\nitem1.X-ABADR:us\nitem2.ADR;type=HOME;type=pref:;;3 Acacia Avenue;Hoitem2.X-ABADR:us\nEND:VCARD"}' http://localhost:8080/chat/send/contact
```

---

## Chat Presence Indication

Sends indication if you are writing/composing a text or audio message to the other party. possible states are "composing" and "paused". if media is set to "audio" it will indicate an audio message is being recorded.

endpoint: _/chat/presence_

method: **POST**

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","State":"composing","Media":""}' http://localhost:8080/chat/presence
```

---

## Subscribe to Contact Presence

Subscribes to a contact's presence updates (online/offline and last seen). After
subscribing, your configured webhook receives `Presence` events for that contact. You
should be online yourself to receive presence. By default WuzAPI sends an available
presence on connect. When `WUZAPI_AUTO_PRESENCE=unavailable` is configured to preserve
primary-phone push notifications, set your global presence to available before
subscribing. Whether `last_seen` is available depends on the contact's privacy settings.

endpoint: _/user/presence/subscribe_

method: **POST**

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444"}' http://localhost:8080/user/presence/subscribe
```

The resulting webhook `Presence` event looks like:

```json
{
  "type": "Presence",
  "state": "offline",
  "from": "5491155554444@s.whatsapp.net",
  "last_seen": 1750000000
}
```

`last_seen` is a Unix timestamp, present only when the contact is offline and shares
their last seen. When the contact is online, only `type`, `from` and `state` are sent.

---

## Mark message(s) as read

Indicates that one or more messages were read. Id is an array of messages Ids.
The endpoint now supports two methods for chat identification to ensure backward compatibility:

1. New Standard: Use ChatPhone and SenderPhone (recommended).
2. Legacy: Use Chat and Sender (accepts full JID format).

### Priority Logic

The API processes the IDs using the following priority: `ChatPhone` > `Chat` (and `SenderPhone` > `Sender`).

endpoint: _/chat/markread_

method: **POST**

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Id":["AABBCCDD112233", "IIOOPPLL43332"], "ChatPhone":"5491155553934", "SenderPhone":"5491155553935"}' http://localhost:8080/chat/markread
```

---

## React to messages

Sends a reaction for an existing message. Id is the message Id to react to, if its your own message, prefix the Id with the string 'me:'

endpoint: _/chat/react_

method: **POST**

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Phone":"5491155554444","Body":"❤️","Id":"me:069EDE53E81CB5A4773587FB96CB3ED3"}' http://localhost:8080/chat/react
```

---

## Pin / Unpin a message

Pins or unpins an existing message in an individual chat or group. The same endpoint handles both: send `Pin: true` (the default) to pin and `Pin: false` to unpin.

endpoint: _/chat/pin_

method: **POST**

Required headers:

```
Token: <USER_TOKEN>
Content-Type: application/json
```

### Request body

| Field | Required | Type | Description |
|---|---|---|---|
| `Chat` | Yes | string | Target chat JID. For groups, the group JID ending in `@g.us`. |
| `Sender` | Required for groups | string | JID of the original message sender. Required for group messages because the message key includes the participant. Optional for one-to-one chats. |
| `Id` | Yes | string | WhatsApp message ID of the message to pin or unpin. |
| `DurationSeconds` | No | integer | How long the message stays pinned. Defaults to `604800`. Only used when pinning. |
| `Pin` | No | boolean | `true` pins the message, `false` unpins it. Defaults to `true`. |

### Allowed durations

| Duration | Seconds |
|---|---|
| 24 hours | `86400` |
| 7 days | `604800` (default) |
| 30 days | `2592000` |

When `Pin` is `false`, `DurationSeconds` is ignored.

### Pin a group message for 7 days

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Chat":"120363012345678901@g.us","Sender":"5491123456789@s.whatsapp.net","Id":"3EB0ABCDEF1234567890","DurationSeconds":604800,"Pin":true}' http://localhost:8080/chat/pin
```

### Pin a group message for 24 hours

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Chat":"120363012345678901@g.us","Sender":"5491123456789@s.whatsapp.net","Id":"3EB0ABCDEF1234567890","DurationSeconds":86400,"Pin":true}' http://localhost:8080/chat/pin
```

### Unpin a group message

```
curl -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Chat":"120363012345678901@g.us","Sender":"5491123456789@s.whatsapp.net","Id":"3EB0ABCDEF1234567890","Pin":false}' http://localhost:8080/chat/pin
```

### Example responses

Pin success:

```json
{
  "Details": "Message pinned",
  "Chat": "120363012345678901@g.us",
  "Id": "3EB0ABCDEF1234567890",
  "DurationSeconds": 604800,
  "Timestamp": "2026-06-18T12:34:56Z"
}
```

Unpin success:

```json
{
  "Details": "Message unpinned",
  "Chat": "120363012345678901@g.us",
  "Id": "3EB0ABCDEF1234567890",
  "Timestamp": "2026-06-18T12:34:56Z"
}
```

### Notes

- For group messages the `Sender` field is mandatory and must be the JID of the original message sender. If it is wrong or missing, WhatsApp may ignore the pin.
- The linked account must have permission to pin in the target group (if the group restricts pinning to admins, the account must be an admin). The transport may report success even when WhatsApp silently ignores an unauthorized pin.

---

## Download Image

Downloads an Image from a message and retrieves it Base64 media encoded. Provide `DirectPath` or `Url` (the path is derived from `Url` when `DirectPath` is omitted). Encrypted media requires `MediaKey`, `FileEncSHA256`, and `FileSHA256`. For unencrypted Channel/Newsletter media, omit `MediaKey` and `FileEncSHA256` or pass empty strings; `FileSHA256` is optional and is verified when supplied. `Mimetype` labels the returned data URL. These rules also apply to `/chat/downloadsticker`.

endpoint: _/chat/downloadimage_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Url":"https://mmg.whatsapp.net/d/f/Apah954sUug5I9GnQsmXKPUdUn3ZPKGYFnscJU02dpuD.enc","Mimetype":"image/jpeg", "FileSHA256":"nMthnfkUWQiMfNJpA6K9+ft+Dx9Mb1STs+9wMHjeo/M=","FileLength":2039,"MediaKey":"vq0RR0nYGkxm2HrpwUp3sK8A7Nr1KUcOiBHrT1hg+PU=","FileEncSHA256":"6bMVZ5dRf9JKxJSUgg4w1h3iSYA3dM8gEQxaMPwoONc="}' http://localhost:8080/chat/downloadimage
```

---

## Download Video

Downloads a Video from a message and retrieves it Base64 media encoded. Provide `DirectPath` or `Url` (the path is derived from `Url` when `DirectPath` is omitted). Encrypted media requires `MediaKey`, `FileEncSHA256`, and `FileSHA256`. For unencrypted Channel/Newsletter media, omit `MediaKey` and `FileEncSHA256` or pass empty strings; `FileSHA256` is optional and is verified when supplied. `Mimetype` labels the returned data URL. These rules also apply to `/chat/downloadsticker`.

endpoint: _/chat/downloadvideo_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Url":"https://mmg.whatsapp.net/d/f/Apah954sUug5I9GnQsmXKPUdUn3ZPKGYFnscJU02dpuD.enc","Mimetype":"video/mp4", "FileSHA256":"nMthnfkUWQiMfNJpA6K9+ft+Dx9Mb1STs+9wMHjeo/M=","FileLength":2039,"MediaKey":"vq0RR0nYGkxm2HrpwUp3sK8A7Nr1KUcOiBHrT1hg+PU=","FileEncSHA256":"6bMVZ5dRf9JKxJSUgg4w1h3iSYA3dM8gEQxaMPwoONc="}' http://localhost:8080/chat/downloadvideo
```

---

## Download Audio

Downloads an Audio from a message and retrieves it Base64 media encoded. Provide `DirectPath` or `Url` (the path is derived from `Url` when `DirectPath` is omitted). Encrypted media requires `MediaKey`, `FileEncSHA256`, and `FileSHA256`. For unencrypted Channel/Newsletter media, omit `MediaKey` and `FileEncSHA256` or pass empty strings; `FileSHA256` is optional and is verified when supplied. `Mimetype` labels the returned data URL. These rules also apply to `/chat/downloadsticker`.

endpoint: _/chat/downloadaudio_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Url":"https://mmg.whatsapp.net/d/f/Apah954sUug5I9GnQsmXKPUdUn3ZPKGYFnscJU02dpuD.enc","Mimetype":"audio/ogg; codecs=opus", "FileSHA256":"nMthnfkUWQiMfNJpA6K9+ft+Dx9Mb1STs+9wMHjeo/M=","FileLength":2039,"MediaKey":"vq0RR0nYGkxm2HrpwUp3sK8A7Nr1KUcOiBHrT1hg+PU=","FileEncSHA256":"6bMVZ5dRf9JKxJSUgg4w1h3iSYA3dM8gEQxaMPwoONc="}' http://localhost:8080/chat/downloadaudio
```

---

## Download Document

Downloads a Document from a message and retrieves it Base64 media encoded. Provide `DirectPath` or `Url` (the path is derived from `Url` when `DirectPath` is omitted). Encrypted media requires `MediaKey`, `FileEncSHA256`, and `FileSHA256`. For unencrypted Channel/Newsletter media, omit `MediaKey` and `FileEncSHA256` or pass empty strings; `FileSHA256` is optional and is verified when supplied. `Mimetype` labels the returned data URL. These rules also apply to `/chat/downloadsticker`.

endpoint: _/chat/downloaddocument_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"Url":"https://mmg.whatsapp.net/d/f/Apah954sUug5I9GnQsmXKPUdUn3ZPKGYFnscJU02dpuD.enc","Mimetype":"application/pdf", "FileSHA256":"nMthnfkUWQiMfNJpA6K9+ft+Dx9Mb1STs+9wMHjeo/M=","FileLength":2039,"MediaKey":"vq0RR0nYGkxm2HrpwUp3sK8A7Nr1KUcOiBHrT1hg+PU=","FileEncSHA256":"6bMVZ5dRf9JKxJSUgg4w1h3iSYA3dM8gEQxaMPwoONc="}' http://localhost:8080/chat/downloaddocument
```

---

## Group

The following _group_ endpoints are used to gather information or perfrom actions in chat groups.

## List subscribed groups

Returns complete list of subscribed groups

endpoint: _/group/list_

method: **GET**


```
curl -s -X GET -H 'Token: 1234ABCD' http://localhost:8080/group/list 
```

Response:
```json
{
  "code": 200,
  "data": {
    "Groups": [
      {
        "AnnounceVersionID": "1650572126123738",
        "DisappearingTimer": 0,
        "GroupCreated": "2022-04-21T17:15:26-03:00",
        "IsAnnounce": false,
        "IsEphemeral": false,
        "IsLocked": false,
        "JID": "120362023605733675@g.us",
        "Name": "Super Group",
        "NameSetAt": "2022-04-21T17:15:26-03:00",
        "NameSetBy": "5491155554444@s.whatsapp.net",
        "OwnerJID": "5491155554444@s.whatsapp.net",
        "ParticipantVersionID": "1650234126145738",
        "Participants": [
          {
            "IsAdmin": true,
            "IsSuperAdmin": true,
            "JID": "5491155554444@s.whatsapp.net"
          },
          {
            "IsAdmin": false,
            "IsSuperAdmin": false,
            "JID": "5491155553333@s.whatsapp.net"
          },
          {
            "IsAdmin": false,
            "IsSuperAdmin": false,
            "JID": "5491155552222@s.whatsapp.net"
          }
        ],
        "Topic": "",
        "TopicID": "",
        "TopicSetAt": "0001-01-01T00:00:00Z",
        "TopicSetBy": ""
      }
    ]
  },
  "success": true
}
```

---

## Get group invite link

Gets the invite link for a group

endpoint: _/group/invitelink_

method: **GET**


```
curl -s -X GET -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"GroupJID":"120362023605733675@g.us"}' http://localhost:8080/group/invitelink 
```

Response: 

```json
{
  "code": 200,
  "data": {
    "InviteLink": "https://chat.whatsapp.com/HffXhYmzzyJGec61oqMXiz"
  },
  "success": true
}
```

---

## Gets group information

Retrieves information about a specific group

endpoint: _/group/info_

method: **GET**


```
curl -s -X GET -H 'Token: 1234ABCD' -H 'Content-Type: application/json' --data '{"GroupJID":"120362023605733675@g.us"}' http://localhost:8080/group/info
```

Response: 

```json
{
  "code": 200,
  "data": {
    "AnnounceVersionID": "1650572126123738",
    "DisappearingTimer": 0,
    "GroupCreated": "2022-04-21T17:15:26-03:00",
    "IsAnnounce": false,
    "IsEphemeral": false,
    "IsLocked": false,
    "JID": "120362023605733675@g.us",
    "Name": "Super Group",
    "NameSetAt": "2022-04-21T17:15:26-03:00",
    "NameSetBy": "5491155554444@s.whatsapp.net",
    "OwnerJID": "5491155554444@s.whatsapp.net",
    "ParticipantVersionID": "1650234126145738",
    "Participants": [
      {
        "IsAdmin": true,
        "IsSuperAdmin": true,
        "JID": "5491155554444@s.whatsapp.net"
      },
      {
        "IsAdmin": false,
        "IsSuperAdmin": false,
        "JID": "5491155553333@s.whatsapp.net"
      },
      {
        "IsAdmin": false,
        "IsSuperAdmin": false,
        "JID": "5491155552222@s.whatsapp.net"
      }
    ],
    "Topic": "",
    "TopicID": "",
    "TopicSetAt": "0001-01-01T00:00:00Z",
    "TopicSetBy": ""
  },
  "success": true
}
```

---

## Changes group photo

Allows you to change a group photo/image. **WhatsApp only accepts JPEG format for group photos.**

endpoint: _/group/photo_

method: **POST**

**Parameters:**
- `GroupJID`: The JID of the group
- `Image`: Base64 encoded JPEG image data with data URL format (must be "data:image/jpeg;base64,...")

**Important Notes:**
- Only JPEG format is supported (WhatsApp requirement)
- Image will be automatically resized if too large
- Transparent images will be converted to JPEG with white background

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"GroupJID":"120362023605733675@g.us","Image":"data:image/jpeg;base64,/9j/4AAQSkZJRgABAQAAAQABAAD..."}' http://localhost:8080/group/photo 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group Photo set successfully",
    "PictureID": "122233212312"
  },
  "success": true
}
```


---

## Changes group name

Allows you to change a group name

endpoint: _/group/name_

method: **POST**



```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"GroupJID":"120362023605733675@g.us","Name":"New Group Name"}' http://localhost:8080/group/name 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group Name set successfully"
  },
  "success": true
}
```

---

## Create group

Creates a new WhatsApp group with specified name and participants

endpoint: _/group/create_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"name":"My New Group","participants":["5491155553934","5491155553935"]}' http://localhost:8080/group/create 
```

Optionally, set who can add participants with `memberaddmode`: `"admin_add"` (only admins) or `"all_member_add"` (any participant). When omitted, whatsmeow's default applies (`all_member_add`).

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"name":"My New Group","participants":["5491155553934"],"memberaddmode":"admin_add"}' http://localhost:8080/group/create 
```

Response:

```json
{
  "code": 200,
  "data": {
    "JID": "120363123456789@g.us",
    "Name": "My New Group",
    "OwnerJID": "5491155554444@s.whatsapp.net",
    "GroupCreated": "2023-12-01T10:00:00Z",
    "Participants": [
      {
        "IsAdmin": true,
        "IsSuperAdmin": true,
        "JID": "5491155554444@s.whatsapp.net"
      },
      {
        "IsAdmin": false,
        "IsSuperAdmin": false,
        "JID": "5491155553934@s.whatsapp.net"
      }
    ]
  },
  "success": true
}
```

---

## Set group locked status

Configures whether only admins can modify group info (locked) or all participants can modify (unlocked)

endpoint: _/group/locked_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"groupjid":"120362023605733675@g.us","locked":true}' http://localhost:8080/group/locked 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group locked setting updated successfully"
  },
  "success": true
}
```

---

## Set group member add mode

Configures who can add participants to the group: only admins (`admin_add`) or any participant (`all_member_add`)

endpoint: _/group/memberaddmode_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"groupjid":"120362023605733675@g.us","mode":"admin_add"}' http://localhost:8080/group/memberaddmode 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group member add mode updated successfully"
  },
  "success": true
}
```

---

## Set disappearing timer

Configures ephemeral/disappearing messages for the group. Messages will automatically disappear after the specified duration.

endpoint: _/group/ephemeral_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"groupjid":"120362023605733675@g.us","duration":"24h"}' http://localhost:8080/group/ephemeral 
```

Valid duration values:
- `"24h"` - 24 hours
- `"7d"` - 7 days  
- `"90d"` - 90 days
- `"off"` - Disable disappearing messages

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Disappearing timer set successfully"
  },
  "success": true
}
```

---

## Remove group photo

Removes the current photo/image from the specified WhatsApp group

endpoint: _/group/photo/remove_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"groupjid":"120362023605733675@g.us"}' http://localhost:8080/group/photo/remove 
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group photo removed successfully"
  },
  "success": true
}
```

---

## List pending join requests

Lists participants who have requested to join the group. Requires join approval mode to be enabled on the group and the session to be a group admin.

endpoint: _/group/requestparticipants_

method: **GET**

```
curl -s -X GET -H 'Token: 1234ABCD' 'http://localhost:8080/group/requestparticipants?groupJID=120362023605733675@g.us'
```

Response:

```json
{
  "code": 200,
  "data": [
    {
      "JID": "70072425046185@lid",
      "RequestedAt": "2026-05-27T00:34:40-03:00"
    }
  ],
  "success": true
}
```

---

## Approve or reject join requests

Approves or rejects participants who requested to join the group. Use the `JID` values returned by `/group/requestparticipants` in the `Phone` array.

endpoint: _/group/updaterequestparticipants_

method: **POST**

`Action` must be `"approve"` or `"reject"`.

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"GroupJID":"120362023605733675@g.us","Phone":["70072425046185@lid"],"Action":"approve"}' http://localhost:8080/group/updaterequestparticipants
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group request participants updated successfully"
  },
  "success": true
}
```

---

## Set group join approval mode

Enables or disables the requirement that new members be approved by an admin before joining the group.

endpoint: _/group/joinapprovalmode_

method: **POST**

```
curl -s -X POST -H 'Token: 1234ABCD' -H 'Content-Type: application/json' -d '{"groupjid":"120362023605733675@g.us","mode":true}' http://localhost:8080/group/joinapprovalmode
```

Response:

```json
{
  "code": 200,
  "data": {
    "Details": "Group join approval mode updated successfully"
  },
  "success": true
}
```

# S3 Storage Integration for WuzAPI

## Overview

WuzAPI now supports S3-compatible storage for media files, allowing you to store WhatsApp media (images, videos, audio, and documents) in cloud storage services instead of or in addition to base64 encoding in webhooks.

## Features

- **Multi-tenant Support**: Each user can configure their own S3 storage
- **Multiple Providers**: Support for AWS S3, MinIO, Backblaze B2, and other S3-compatible services
- **Flexible Delivery**: Choose between base64, S3 URL, or both in webhooks
- **Automatic Organization**: Files are organized by user, contact, date, and media type
- **Public Access**: Media files are stored with public-read permissions for easy preview
- **Retention Management**: Configurable retention period with automatic expiration
- **CDN Support**: Option to use custom public URLs for CDN integration

## API Endpoints

### Configure S3 Storage
```
POST /session/s3/config
```

Configure S3 storage settings for the authenticated user.

**Request Body:**
```json
{
  "enabled": true,
  "endpoint": "https://s3.amazonaws.com",
  "region": "us-east-1", 
  "bucket": "my-whatsapp-media",
  "access_key": "AKIAIOSFODNN7EXAMPLE",
  "secret_key": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
  "path_style": false,
  "public_url": "https://cdn.example.com",
  "media_delivery": "both",
  "retention_days": 30
}
```

**Parameters:**
- `enabled`: Enable/disable S3 storage
- `endpoint`: S3 endpoint URL (leave empty for AWS S3)
- `region`: S3 region
- `bucket`: S3 bucket name
- `access_key`: S3 access key ID
- `secret_key`: S3 secret access key
- `path_style`: Use path-style URLs (required for MinIO)
- `public_url`: Custom public URL for accessing files (optional)
- `media_delivery`: Delivery method - "base64", "s3", or "both"
- `retention_days`: Days to retain files (0 for no expiration)

### Get S3 Configuration
```
GET /session/s3/config
```

Retrieve current S3 configuration (access key is masked).

**Response:**
```json
{
  "code": 200,
  "data": {
    "enabled": true,
    "endpoint": "https://s3.amazonaws.com",
    "region": "us-east-1",
    "bucket": "my-whatsapp-media",
    "access_key": "***",
    "path_style": false,
    "public_url": "",
    "media_delivery": "both",
    "retention_days": 30
  },
  "success": true
}
```

### Test S3 Connection
```
POST /session/s3/test
```

Test S3 connection with current configuration.

**Response:**
```json
{
  "code": 200,
  "data": {
    "Details": "S3 connection test successful",
    "Bucket": "my-whatsapp-media",
    "Region": "us-east-1"
  },
  "success": true
}
```

### Delete S3 Configuration
```
DELETE /session/s3/config
```

Remove S3 configuration and revert to base64-only delivery.

## S3 Provider Examples

### AWS S3
```json
{
  "enabled": true,
  "endpoint": "",
  "region": "us-east-1",
  "bucket": "my-bucket",
  "access_key": "AKIAIOSFODNN7EXAMPLE",
  "secret_key": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
  "path_style": false,
  "media_delivery": "s3",
  "retention_days": 30
}
```

### MinIO
```json
{
  "enabled": true,
  "endpoint": "https://minio.example.com",
  "region": "us-east-1",
  "bucket": "whatsapp-media",
  "access_key": "minioadmin",
  "secret_key": "minioadmin",
  "path_style": true,
  "media_delivery": "both",
  "retention_days": 0
}
```

### Backblaze B2
```json
{
  "enabled": true,
  "endpoint": "https://s3.us-west-004.backblazeb2.com",
  "region": "us-west-004",
  "bucket": "my-b2-bucket",
  "access_key": "0004b0000000000000000000001",
  "secret_key": "K004XXXXXXXXXXXXXXXXXXXXXXXX",
  "path_style": false,
  "media_delivery": "s3",
  "retention_days": 90
}
```

## File Organization

Media files are stored in S3 with the following structure:

```
users/{user_id}/{inbox|outbox}/{contact_jid}/{year}/{month}/{day}/{media_type}/{message_id}.{ext}
```

Example:
```
users/abc123/inbox/5491155553934_s.whatsapp.net/2024/12/25/images/3EB06F9067F80BAB89FF.jpg
```

## Webhook Payload

When S3 is enabled, webhook payloads will include S3 information based on the `media_delivery` setting:

### S3 Only (`media_delivery: "s3"`)
```json
{
  "event": {
    "Info": { ... },
    "Message": { ... }
  },
  "s3": {
    "url": "https://my-bucket.s3.us-east-1.amazonaws.com/users/abc123/inbox/...",
    "key": "users/abc123/inbox/5491155553934/2024/12/25/images/3EB06F9067F80BAB89FF.jpg",
    "bucket": "my-bucket",
    "size": 245632,
    "mimeType": "image/jpeg",
    "fileName": "3EB06F9067F80BAB89FF.jpg"
  }
}
```

### Both S3 and Base64 (`media_delivery: "both"`)
```json
{
  "event": { ... },
  "base64": "/9j/4AAQSkZJRgABAQAAAQ...",
  "mimeType": "image/jpeg",
  "fileName": "3EB06F9067F80BAB89FF.jpg",
  "s3": {
    "url": "https://my-bucket.s3.us-east-1.amazonaws.com/users/abc123/inbox/...",
    "key": "users/abc123/inbox/5491155553934/2024/12/25/images/3EB06F9067F80BAB89FF.jpg",
    "bucket": "my-bucket",
    "size": 245632,
    "mimeType": "image/jpeg",
    "fileName": "3EB06F9067F80BAB89FF.jpg"
  }
}
```

## Bucket Policy

Ensure your S3 bucket has the appropriate policy for public read access:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "PublicReadGetObject",
      "Effect": "Allow",
      "Principal": "*",
      "Action": "s3:GetObject",
      "Resource": "arn:aws:s3:::my-bucket/*"
    }
  ]
}
```

## Important Notes

1. **Security**: Store S3 credentials securely. They are encrypted in the database but should still be treated as sensitive.

2. **Costs**: S3 storage and bandwidth costs apply based on your provider's pricing.

3. **Performance**: S3 upload is synchronous. Large files may slightly delay webhook delivery.

4. **Fallback**: If S3 upload fails, the webhook is still sent (without S3 data if `media_delivery` is "s3" only).

5. **Retention**: Files are automatically deleted after the retention period if set. Use 0 for permanent storage.

6. **Public Access**: Files are stored with public-read permissions. Do not use this for sensitive data without additional security measures.

## Migration Guide

To migrate from base64-only to S3 storage:

1. Configure S3 with `media_delivery: "both"` initially
2. Update your webhook handler to support both formats
3. Test thoroughly with various media types
4. Switch to `media_delivery: "s3"` once confirmed working
5. Update webhook handler to use S3 URLs exclusively

## Troubleshooting

### Connection Test Fails
- Verify credentials are correct
- Check bucket exists and is accessible
- Ensure region is correct
- For MinIO, ensure `path_style: true` is set

### Files Not Accessible
- Check bucket policy allows public read
- Verify CORS settings if accessing from browser
- Ensure `public_url` is correct if using CDN

### Webhook Missing S3 Data
- Check `media_delivery` setting
- Verify S3 is enabled
- Check logs for upload errors
- Test S3 connection


## Webhook format configuration

Starting from version X.X.X, you can choose the format for sending webhook data using the `WEBHOOK_FORMAT` environment variable.

### Available options
- `form` (default): Sends data as `application/x-www-form-urlencoded`, with the JSON in the `jsonData` field and the token in the `token` field.
- `json`: Sends data as `application/json`, with the full event JSON as the body and the `token` field included.

### How to configure

In your terminal, set the variable before starting the service:

```bash
export WEBHOOK_FORMAT=json # or "form" for the default
```

### Payload examples

**Form mode (default):**

```
POST /webhook
Content-Type: application/x-www-form-urlencoded

jsonData={...json...}&token=YOUR_TOKEN
```

**JSON mode:**

```
POST /webhook
Content-Type: application/json

{
  "event": {...},
  "type": "ReadReceipt",
  ...
  "token": "YOUR_TOKEN"
}
```

### Notes
- The `form` mode ensures compatibility with legacy or older webhook systems.
- The `json` mode is recommended for modern integrations and easier backend parsing.
- If you do not set the variable, the system will use `form` mode by default.

## Mark audio as played

`POST /chat/markplayed` (stdio: `chat.markplayed`) sends a played receipt for
incoming audio/voice notes. Uses the same payload as `/chat/markread`:

```json
{"Id":["MESSAGE_ID"],"ChatPhone":"5491112345678@s.whatsapp.net"}
```

For group messages, set `ChatPhone` to the group JID and supply `SenderPhone`.
All IDs in one request must belong to that chat and sender. This sends receipt
metadata; it does not play audio or verify its media type locally.

## Star or unstar a message

`POST /chat/star` (stdio: `chat.star`):

```json
{"Chat":"120363407915251919@g.us","Sender":"5491112345678@s.whatsapp.net","Id":"MESSAGE_ID","FromMe":false,"Star":true}
```

`Star` and `FromMe` must be explicitly supplied. Set `Star:false` to unstar.
`Sender` is required for groups and identifies the original message author;
for direct chats it defaults to `Chat`. Use the exact message ID and author
JID (including LID when applicable). This updates WhatsApp's synchronized
starred-message state.

## Pin or unpin a chat conversation

`POST /chat/pinchat` (stdio: `chat.pinchat`) pins a conversation in WhatsApp's
chat list. The existing `/chat/pin` endpoint pins an individual message.

```json
{"Chat":"5491112345678@s.whatsapp.net","Pin":true}
```

`Pin` must be explicitly supplied; use `false` to unpin. Direct chats (phone or
LID JIDs) and group chats are supported. WhatsApp applies its own pin limits.

## Conversation mute and unread state

These endpoints update WhatsApp's synchronized conversation settings. They do
not filter WuzAPI webhooks or change your application's notifications.

- `POST /chat/mute` (stdio `chat.mute`):
  `{"Chat":"123@g.us","Mute":true,"DurationSeconds":3600}`.
  Omit duration or use zero for indefinite mute; `Mute:false` unmutes and
  requires zero/omitted duration. Negative or overflowing durations are rejected.
- `POST /chat/unread` (stdio `chat.unread`):
  `{"Chat":"123@g.us","Unread":true}`. Use false to clear the unread flag.
  This changes the conversation flag; use `/chat/markread` for message receipts.

Both require a user token and explicit boolean, support individual phone/LID and
group chats, and return the normal success envelope with `Details: Updated`.
No local persistence or migration is added. Unknown fields and trailing JSON
are rejected.

## Delete a chat conversation

`POST /chat/deletechat` (stdio `chat.deletechat`) deletes a whole conversation
on every device of the account, like "Delete chat" in the phone app. It is an
app state change; `/chat/delete` revokes a single message instead.

```json
{"Chat":"5491112345678@s.whatsapp.net","DeleteMedia":false,"LastMessageTimestamp":1700000000,"LastMessageId":"MESSAGE_ID","LastMessageFromMe":false}
```

Only `Chat` is required (phone/LID and group JIDs). WhatsApp clients use the
last message to decide what the deletion covers, so send it when you know it:
`LastMessageTimestamp` (Unix seconds), `LastMessageId` and `LastMessageFromMe`.
`LastMessageSender` is required when that message was sent by someone else in a
group, and rejected otherwise. Without them the range ends at the current time
and has no message key. `DeleteMedia:true` also deletes the chat's media files
from the devices. The messages stored in WuzAPI's message history are not
deleted. Success returns `Details: Updated`; unknown fields and trailing JSON are
rejected.

## WhatsApp labels

Authenticated label operations update WhatsApp app state (account/client support
is determined by WhatsApp, especially for Business accounts):

| POST endpoint | Stdio method | Payload example |
|---|---|---|
| `/labels/edit` | `labels.edit` | `{"LabelID":"7","Name":"Customer","Color":3,"Deleted":false}` |
| `/labels/chat` | `labels.chat` | `{"Chat":"123@g.us","LabelID":"7","Labeled":true}` |
| `/labels/message` | `labels.message` | `{"Chat":"123@g.us","LabelID":"7","Id":"MESSAGE_ID","Labeled":true}` |

Use `Deleted:true` with `LabelID` to delete a label; use `Labeled:false` to remove
an association. All booleans must be explicit. Label IDs are canonical unsigned
32-bit decimal strings. Callers choose an unused ID to create a label and reuse
an existing ID to edit it; WuzAPI does not allocate IDs. Creation/edit requires
a nonblank name (at most 100 characters) and palette color 0–19.

These are write endpoints; no label catalog, listing, or local label database
is introduced. Applications must retain IDs and coordinate edits with other
clients. Success returns `Details: Updated`; failures use the normal error
envelope. Unknown fields and trailing JSON are rejected.

## Vote in a poll

`POST /chat/poll/vote` (stdio `chat.poll.vote`), authenticated with the session's
user token:

```json
{"Chat":"123@g.us","Sender":"456@lid","Id":"POLL_MESSAGE_ID","FromMe":false,"Options":["Yes"]}
```

Supply the original poll's exact chat, creator (`Sender`), message ID and
`FromMe` flag from its message metadata. `FromMe` describes the poll creator,
not the vote sender. Use the original PN/LID JIDs; do not substitute another
address for the same account. `Options` contains exact, distinct option names;
an explicit empty array retracts the vote. Missing/null options are rejected.

Whatsmeow must have the original poll's message secret in this session's store.
If unavailable, vote construction fails and nothing is sent. WuzAPI does not
fetch missing secrets or validate options against a retained poll catalog;
the caller must respect the poll's available options and selection limit.
Success returns `Id` (the new vote message ID), Unix `Timestamp`, and
`Details: Sent`. Failed sends are not automatically replayed because their
outcome may be uncertain. No new table is required.

## Business profile lookup

`POST /user/business-profile` (stdio `user.business-profile`) requires a user
token and a single individual account:

```json
{"Phone":"5491112345678"}
```

International numbers without `+`, phone JIDs (`@s.whatsapp.net`), and LID JIDs
(`@lid`) are accepted. Groups/channels and missing identifiers are rejected.
The lookup uses the authenticated user's WhatsApp session.

Success returns the Whatsmeow business profile inside the standard `data`
envelope: `JID`, `Address`, `Email`, `Categories`, `ProfileOptions`,
`BusinessHoursTimeZone`, and `BusinessHours`. Fields may be empty when WhatsApp
does not provide them. No local cache or database table is added. A nil result
returns 404; upstream lookup failures use the standard 500 error envelope,
including when WhatsApp cannot provide a profile for a non-business account.
Unknown fields and trailing JSON are rejected.

## Web client history and voice recordings

The bundled Svelte messaging client is available at `/client/`. See
[the client guide](webclient/README.md) for setup, polling, media requirements,
and history availability. All three endpoints below use the normal user-token
header. Existing history and JSON audio endpoints are unchanged.

### List the current user's conversations

`GET /chat/conversations?limit=100&offset=0`

Returns the latest stored message summary for each chat belonging to the
current user. `limit` is 1–200 (default 100); `offset` is nonnegative. The response
`data` contains `chats`, `has_more`, and `next_offset`. Each summary includes
`chat_jid`, `message_id`, `sender_jid`, `timestamp`, `message_type`, and
`text_content`. No other user's chat index is included. History must be enabled
(501 otherwise); empty lists are returned as `[]`. Responses are not cacheable.
Stdio method: `chat.conversations`, with optional `limit` and `offset` params.

### Read a page of stored messages

`GET /chat/messages?chat_jid=777%40lid&limit=50&before=123`

`chat_jid` is required. `limit` is 1–100 (default 50). Omit `before` for the newest
page; use the returned `next_before` as `before` to load older messages. The
response `data` contains `messages` (the existing history message format),
`has_more`, and `next_before`. Messages sort by timestamp descending, then row ID
descending, including when timestamps are equal. Pagination anchors must belong
to the current user and chat. A missing/pruned cursor returns 404; refresh the
chat to start again. History must be enabled (501 otherwise). Responses use
`Cache-Control: no-store`.

Stdio method: `chat.messages`, with `chat_jid`, optional `limit`, and optional
`before`. This endpoint reads local history; it does not ask WhatsApp to recover
messages. Use the existing `/session/history` request for phone-side recovery.

### Send a browser voice recording

`POST /chat/send/voice` (`multipart/form-data`)

Fields: `Phone` (destination), `Audio` (recording file), optional `Seconds`
(duration metadata, 0–300), and optional `Id` (message ID). Accepts up to 16 MiB of input; converts audio to mono 48 kHz OGG/Opus at
24 kbit/s with FFmpeg/libopus, capped at five minutes. Conversion has a 45-second
timeout. The existing `/chat/send/audio` handler then sends the result with
`ptt: true`. Success has the normal audio `Details`, `Timestamp`, and `Id` data.
Malformed/oversized uploads return 400, conversion failures return 422, and
session/send failures use the existing audio errors. Converted temporary files
are removed after the request.

```sh
curl -X POST http://localhost:8080/chat/send/voice \
  -H 'token: YOUR_USER_TOKEN' \
  -F 'Phone=777@lid' -F 'Audio=@recording.webm'
```

This multipart endpoint is HTTP-only. Stdio clients continue to send prepared
audio through `chat.send.audio`. Microphone capture in the web client requires
HTTPS or localhost.

### Legacy chat history index

`GET /chat/history?chat_jid=index` returns only the authenticated user's
conversation metadata. The `data` object is keyed by that user's ID and contains
an array of `{ "chat_jid": "777@lid", "last_updated": "2026-11-11T12:00:00Z" }`
entries, ordered by latest message time descending. It is `{}` when the user has
no stored messages. History must be enabled. Other users' IDs, chats, and activity
timestamps are never included.

Stdio method: `chat.history`, with `token` and `chat_jid: "index"`.

## Group participant changes in GroupInfo webhooks

`GroupInfo` webhook payloads keep the raw event in `event` and, when members change, also include a flat summary similar to WAHA's `group.v2.participants`, so integrations do not need to diff the raw event:

```json
"groupParticipants": [
  {"group": "120363000000000000@g.us", "action": "join", "participants": ["111@lid"], "author": "222@lid", "authorPN": "5511900000000@s.whatsapp.net", "joinReason": "invite"},
  {"group": "120363000000000000@g.us", "action": "leave", "participants": ["333@lid"]}
]
```

`action` is `join`, `leave`, `promote` or `demote`. Name, topic and settings changes do not add this field.

## Channels, communities and group metrics

All endpoints use the user `token` header and require a connected session.

| Method | Path | Body / query | Notes |
|---|---|---|---|
| POST | `/newsletter/create` | `{"Name","Description","Picture"}` | Optional base64 or data URL picture, up to 5 MiB decoded (5,242,880 bytes). A failed creation may accept the terms and retry once while the client is connected and the request is active. |
| GET | `/newsletter/info` | `?jid=` or `?code=` (invite code or full channel link) | The invite key must be nonempty. Returns metadata including subscriber count and viewer role. |
| GET | `/newsletter/messages` | `?jid=&count=20&before=` | Posts with `ServerID`, `Views`, `Reactions`, `ReactionsTotal`, plus `Totals`. WhatsApp only returns view counts to channel admins. |
| GET | `/newsletter/updates` | `?jid=&after=&count=` | View/reaction counters for posts after the given `ServerID`. `after` is required: WhatsApp does not answer without it (nor with `since`). |
| POST | `/newsletter/subscribe` | `{"JID"}` | Subscribes to live updates so `NewsletterLiveUpdate` webhooks fire (previously nothing subscribed). Returns `DurationSeconds`; renew before it expires. |
| POST | `/newsletter/react` | `{"JID","ServerID","Reaction","MessageID"}` | Empty `Reaction` removes it. |
| POST | `/newsletter/markviewed` | `{"JID":"123@newsletter","ServerIDs":[1,2]}` | Supply 1 to 100 positive integer IDs. |
| GET | `/community/list` | `?type=community\|announcement\|group\|all` | Filters joined groups (default `community`). |
| POST | `/community/link` / `/community/unlink` | `{"CommunityJID","GroupJID"}` | Requires community admin. The link can take a few seconds to show in `/community/subgroups`. |
| GET | `/community/subgroups` | `?communityJID=` | Linked groups, including the announcement group (`IsDefaultSubGroup`). |
| GET | `/community/participants` | `?communityJID=` | Participants across linked groups. To add members to a community, add them to its announcement group with `/group/updateparticipants`. |
| GET | `/group/members/export` | `?groupJID=&format=csv` | JSON by default; CSV with jid, phone_number, lid, display_name, is_admin, is_super_admin. |
| GET | `/group/stats` | `?groupJID=123@g.us&days=30&tz=UTC` | Messages per member, per day and per type, active and silent members, computed from this instance's message history (history must be enabled). |

To post to a channel the account owns or administers, use the regular send endpoints with the channel JID as `Phone` (e.g. `120363000000000000@newsletter`), such as `/chat/send/text`, `/chat/send/image` and `/chat/send/video`. Media for a channel is uploaded unencrypted and sent with its media handle, as WhatsApp requires (`/chat/send/document`, `/chat/send/audio` and `/chat/send/sticker` do the same); media for other recipients is unchanged.

The 512 KiB stdio line limit applies to the full JSON request, including any base64 picture.

Group, community and newsletter IDs in these endpoints accept bare IDs or the matching
`@g.us` or `@newsletter` suffix. Device and agent segments, extra `@` signs and
internal whitespace return HTTP 400.

Available stdio methods include `newsletter.create`, `newsletter.info`, `newsletter.messages`, `newsletter.updates`, `newsletter.subscribe`, `newsletter.react`, `newsletter.markviewed`, `community.list`, `community.link`, `community.unlink`, `community.subgroups`, `community.participants`, `group.members.export`, `group.stats` (query parameters go in `params`).

Group metrics use the WhatsApp send time (`sent_at`), falling back to the storage
time for legacy rows without it. Phone-number and LID aliases for each member,
including messages sent by the account through the API, count as one sender.
Messages without a sender contribute to `Messages`, `ByDay` and `ByType` only.
They do not mark a member as active.

`days` accepts 1 to 365 and defaults to 30. The optional `tz` sets the time zone for
`ByDay` without changing the lookback window. It defaults to `America/Sao_Paulo`
with UTC as a fallback if zone data is unavailable. An unknown zone returns HTTP 400.
The response includes `Truncated: true` only when more than 200,000 history rows
match. In that case the calculation uses the newest 200,000 rows.

The same parameters work in stdio with `group.stats`.

```json
{"jsonrpc":"2.0","id":"stats","method":"group.stats","params":{"token":"USER_TOKEN","groupJID":"123@g.us","days":7,"tz":"UTC"}}
```

## Brazilian ninth digit

Many Brazilian mobile accounts still live under the 12-digit number (55 + area code + 8 digits) while systems store the 13-digit form with the extra 9, or the reverse. Sending to the wrong form fails ("no LID found") or goes nowhere.

For bare Brazilian mobile numbers (`55` + area code + 8 or 9 digits starting with 6-9) that are not already mapped to a LID, send endpoints ask WhatsApp which form exists and send to it. If WhatsApp returns a single account, both forms resolve to it. If it returns multiple accounts, only a unique match for the requested form is used. Otherwise the original number is preserved and that ambiguous form is left uncached. Answers are cached for 24 hours (30 minutes when neither form exists). If WhatsApp cannot answer, the number is used as given. Explicit JIDs (`...@s.whatsapp.net`, `...@lid`) are never changed.

