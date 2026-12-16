# WUZAPI

<img src="static/favicon.ico" width="30"> WuzAPI is an implementation 
of the [@tulir/whatsmeow](https://github.com/tulir/whatsmeow) library as a 
simple RESTful API service with multiple device support and concurrent 
sessions.

Whatsmeow does not use Puppeteer on headless Chrome, nor an Android emulator. It communicates directly with WhatsApp’s WebSocket servers, making it significantly faster and much less demanding on memory and CPU than those solutions. The drawback is that any changes to the WhatsApp protocol could break connections, requiring a library update.

## :warning: Warning

**Using this software in violation of WhatsApp’s Terms of Service can get your number banned**:  
Be very careful—do not use this to send SPAM or anything similar. Use at your own risk. If you need to develop something for commercial purposes, contact a WhatsApp global solution provider and sign up for the WhatsApp Business API service instead.

## Available endpoints

* **Session:** Connect, disconnect, and log out from WhatsApp. Retrieve connection status and QR codes for scanning.
* **Messages:** Send text, image, audio, document, template, video, sticker, location, contact, poll, and image carousel messages.
* **Users:** Check if phone numbers have WhatsApp, get user information and avatars, and retrieve the full contact list.
* **Chat:** Set presence (typing/paused, recording media), mark messages as read, download images from messages, send reactions.
* **Groups:** Create, delete and list groups, get info, get invite links, set participants, change group photos and names.
* **Webhooks:** Set and get webhooks that will be called whenever events or messages are received.
* **HMAC Configuration:** Configure HMAC keys for webhook security and signature verification.

### Webhook HMAC Signing

When HMAC is configured, all webhooks include an `x-hmac-signature` header with SHA-256 HMAC signature.

#### Signature Generation by Content-Type:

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

## Prerequisites

**Required:**
* Go (Go Programming Language)

**Optional:**
* Docker (for containerization)

## Building

```
go build .
```

## Homebrew installation

To install `wuzapi` via [Homebrew](https://brew.sh) use:

```sh
brew install asternic/wuzapi/wuzapi
```

## Run

By default it will start a REST service in port 8080. These are the parameters
you can use to alter behaviour

* -admintoken  : sets authentication token for admin endpoints. If not specified it will be read from .env
* -address  : sets the IP address to bind the server to (default 0.0.0.0)
* -port  : sets the port number (default 8080)
* -logtype : format for logs, either console (default) or json
* -color : enable colored output for console logs
* -osname : Connection OS Name in Whatsapp
* -autopresence : automatic presence after connecting, either available (default) or unavailable
* -proxypoolfallback : when every proxy pool entry is full, either block (default, refuse to connect) or direct (connect without a proxy)
* -skipmedia : Skip downloading media from messages
* -skipcontacts : Do not store contacts and chat settings synced from WhatsApp (see [Contact data minimization](#contact-data-minimization))
* -wadebug : enable whatsmeow debug, either INFO or DEBUG levels are suported
* -webhookverifytls : verify the TLS certificate of webhook receivers (default false, see [Webhook TLS verification](#webhook-tls-verification))

* -sslcertificate : SSL Certificate File
* -sslprivatekey : SSL Private Key File

Example:

To have colored logs:

```
./wuzapi -logtype=console -color=true
```

For JSON logs:

```
./wuzapi -logtype json 
```

With time zone: 

Set `TZ=America/New_York ./wuzapi ...` in your shell or in your .env file or Docker Compose environment: `TZ=America/New_York`.  

## Configuration

WuzAPI uses a `.env` file for configuration. You can use the provided `.env.sample` as a template:

```bash
cp .env.sample .env
```

### Environment Variables

#### Required Settings
```
WUZAPI_ADMIN_TOKEN=your_admin_token_here
```

#### Security Settings

```
WUZAPI_GLOBAL_ENCRYPTION_KEY=your_32_byte_encryption_key_here
WUZAPI_GLOBAL_HMAC_KEY=your_global_hmac_key_here
```

#### User token uniqueness upgrade

Migration 18 adds a unique index on `users.token` for SQLite and PostgreSQL.
It does not rotate tokens, delete accounts, or choose an owner for a shared token.
If any token is duplicated (including an empty token), startup stops before the
migration is recorded and reports up to 20 affected user IDs without printing tokens.

Before upgrading, identify affected accounts without displaying their credentials:

```sql
SELECT id FROM users
WHERE token IN (SELECT token FROM users GROUP BY token HAVING COUNT(*) > 1)
ORDER BY id;
```

Assign distinct, nonblank tokens to the affected accounts using the previous
version's admin update API before the upgrade, or a parameterized database update
while the service is stopped. Update the affected integrations to use their new
tokens, then restart; the migration safely retries. Back up the database before
maintenance. Existing distinct tokens are preserved byte for byte. Authentication
rejects empty and whitespace-only credentials, including legacy entries in cache.
Concurrent user creation and token edits that collide return HTTP `409`.

#### Optional Settings

```
TZ=America/New_York
WEBHOOK_FORMAT=json
SESSION_DEVICE_NAME=WuzAPI
WUZAPI_AUTO_PRESENCE=available
WUZAPI_PROXY_POOL_FALLBACK=block
WUZAPI_PORT=8080
WUZAPI_GLOBAL_WEBHOOK=https://your-global-webhook.url
WEBHOOK_RETRY_ENABLED=true
WEBHOOK_RETRY_COUNT=2
WEBHOOK_RETRY_DELAY_SECONDS=30
WEBHOOK_ERROR_QUEUE_NAME=wuzapi_dead_letter_webhooks
WUZAPI_MEDIA_CONCURRENCY=2
# WUZAPI_MEDIA_TMPDIR=/path/to/disk-backed/temp
```

### Attachment temporary storage

Incoming event attachments and outgoing document, audio, image, video, sticker,
and optional button-image uploads use private temporary files automatically.
`WUZAPI_MEDIA_TMPDIR` defaults to the operating system temporary directory.
`WUZAPI_MEDIA_CONCURRENCY` defaults to `2` and limits simultaneous media downloads,
uploads, decoding, conversions, and delivery-body preparation. Waiting operations
honor cancellation; webhook retry backoff does not hold a media slot.

Use a **disk-backed** writable directory or container volume for memory savings.
A tmpfs mount still consumes RAM. Set the path inside the container and mount the
backing storage there; setting a host path in `.env` alone does not mount it.
The directory must support file locks. Allow space for plaintext, encryption or
conversion scratch files, and base64 delivery bodies (approximately 4/3 of the
attachment size each). Slow receivers and pending retries retain delivery files.

Files are removed when their consumers finish. Each process owns a locked private
directory; later starts reclaim abandoned directories without touching another
running instance. Temporary files are not a durable queue and do not recover
in-flight messages after a crash. Existing API inputs, delivery formats, and URL
size limits are unchanged. JSON request decoding, image pixel decoding, and
RabbitMQ's final payload buffer still have size-dependent memory costs.

See [attachment memory validation](media-memory.md) for measurements and test limits.

### Log verbosity

Set `LOG_LEVEL=warn` in `.env` or the process environment to show warnings and
more severe WuzAPI logs. Accepted values are `trace`, `debug`, `info`, `warn`,
`error`, `fatal`, and `panic`, ignoring case and surrounding whitespace. An unset,
empty, or invalid value preserves the existing verbosity; numeric values and
`disabled` are not accepted. Existing process environment values take precedence
over `.env`, including an explicitly empty value.

The filter is applied before startup messages and works with console and JSON
output. It controls WuzAPI's zerolog logger, not Whatsmeow's `-wadebug` output.
Compose and Swarm forward `LOG_LEVEL`; for Swarm, export it before deploying since
`docker stack deploy` does not automatically read `.env` for substitution.

Per-event traffic is logged at `debug`, since it scales with the volume the
server receives rather than with anything an operator needs to act on:
`Message Received`, `Message delivered`, `Message was read`, `Chat Presence
received`, `Facebook message received` and the delete/edit detections. The
same applies to two webhook notices that describe a supported setup rather
than a problem, and fire once per discarded event: `Skipping webhook. Not
subscribed for this type` (the session subscribed to a subset of the events)
and `No webhook set for user` (RabbitMQ-only or polling setups).

Actions the API performs on request — `Message sent`, `Message deleted`,
`Message pinned` and so on — stay at `info`. Use `LOG_LEVEL=debug` to bring
the per-event traffic back.

### Important Notes

#### Auto-Generated Credentials
If the following settings are not provided, they will be auto-generated:
* `WUZAPI_ADMIN_TOKEN`: Random 32-character token
* `WUZAPI_GLOBAL_ENCRYPTION_KEY`: Random 32-byte key for AES-256 encryption

**Important**: Save auto-generated credentials to your `.env` file or you will lose access to encrypted data and admin functions on restart!

#### Webhook Security
* `WUZAPI_GLOBAL_HMAC_KEY`: Global HMAC key for webhook signing (minimum 32 characters)

#### Database Configuration

**For PostgreSQL:**
```
DB_USER=wuzapi
DB_PASSWORD=wuzapi
DB_NAME=wuzapi
DB_HOST=db  # Use 'db' when running with Docker Compose, or 'localhost' for native execution
DB_PORT=5432
DB_SSLMODE=false
```

**For SQLite (default):**
No database configuration needed - SQLite is used by default if no PostgreSQL settings are provided.

All tables are stored in `dbdata/main.db`. Stop older instances before upgrading:
existing `users.db` tables are migrated automatically on startup. The migration retains
`users.db` as a pre-migration copy (it is not kept in sync), runs once, and aborts without
merging data if an object with the same name already exists in `main.db`.

#### Optional Settings
```
TZ=America/New_York
WEBHOOK_FORMAT=json # or "form" for the default
SESSION_DEVICE_NAME=WuzAPI
WUZAPI_PORT=8080 # Port for the WuzAPI server
WUZAPI_GLOBAL_WEBHOOK= # Global webhook URL for all instances
WUZAPI_AUTO_PRESENCE=available # use unavailable to preserve primary-phone push notifications
WUZAPI_PROXY_POOL_FALLBACK=block # use direct to connect without a proxy when the proxy pool is full
WUZAPI_HISTORY_TRIM_INTERVAL=1 # trim a chat's history on every Nth saved message
WUZAPI_STARTUP_CONNECT_GAP= # e.g. 10m: connect the sessions one at a time at startup (empty or 0: all at once)
WUZAPI_STARTUP_CONNECT_FIRST= # comma-separated user names that connect first
WUZAPI_STARTUP_CONNECT_UNTIL= # RFC3339 time: the gap applies only to a start before it
WUZAPI_WEBHOOK_VERIFY_TLS=false # use true to verify webhook receivers' TLS certificates
```

`WUZAPI_AUTO_PRESENCE` controls the presence announced after a session connects or
its push name changes. The default `available` value preserves the existing behavior
and enables contact presence updates. Set it to `unavailable` to keep the linked
client offline so WhatsApp continues sending push notifications to the primary phone.

`WUZAPI_PROXY_POOL_FALLBACK` applies when the admin [proxy pool](API.md#proxy-pool) has
enabled proxies but all of them are at capacity. The default `block` refuses the connect
with `503`, so a number never silently connects from the host IP. Set it to `direct` to
connect without a proxy instead; nothing is saved, so the next connect tries the pool again.

### Staged startup connect

At startup WuzAPI reconnects every session that was connected at shutdown, all in the
same second. With many sessions this can open all connections at once, which WhatsApp or
a shared proxy may not accept well. Set `WUZAPI_STARTUP_CONNECT_GAP` to connect them one
at a time instead: the first session connects at once and each next one connects the
gap after the previous one started.

```
WUZAPI_STARTUP_CONNECT_GAP=10m
WUZAPI_STARTUP_CONNECT_FIRST=alpha,beta
WUZAPI_STARTUP_CONNECT_UNTIL=2026-12-31T00:00:00Z
```

* `WUZAPI_STARTUP_CONNECT_GAP`: a Go duration such as `30s` or `10m`, at most `24h`. Unset,
  empty or `0` keeps the default behavior (all sessions at once). A value that is set but
  invalid (for example `10min`, or a negative number) logs one error and uses `10m`, so a
  typo does not turn the staging off.
* `WUZAPI_STARTUP_CONNECT_FIRST`: comma-separated user names (`users.name`) that connect first,
  in that order. Every other session follows, sorted by name. A name that matches no
  connected user is ignored with a warning. It has no effect without a gap.
* `WUZAPI_STARTUP_CONNECT_UNTIL`: an RFC3339 time that makes the gap a one-shot window.
  When set, the gap applies only to a process that starts before that time; a later start
  connects every session at once. Unset or empty: the gap applies at every start. An invalid
  value logs one error and the gap applies. It is read once at startup and ignored without a gap.

The sessions connect in a background goroutine, so `/health` and the HTTP server do not
wait. With N sessions the last one connects (N-1) times the gap after the start. A session
that waits answers sends with `no session`; WhatsApp keeps what it missed and delivers it
after the session connects. While a session waits, `/session/status` and its row in
`/admin/users` report `connected: false` plus `startupPending: true` and `startupConnectAt`
(an RFC3339 estimate). At its turn a session is read again from the database and goes through the
same reservation as `/session/connect`: a session that was connected or disconnected in the
meantime is skipped and does not use up a gap. `POST /session/disconnect` on a waiting
session cancels its turn and clears `connected`. The loop stops on SIGTERM or SIGINT.

### Closed-socket recovery

WuzAPI automatically attempts to reconnect a session when a message send or chat
presence request fails with `frame socket is closed`. It waits two seconds for
whatsmeow's normal reconnect to finish, skips recovery if already connected, and
allows at most one recovery request per minute per session. Recovery reuses the
existing session and proxy; it does not retry the failed message or change the
HTTP error response. Connection attempts and failures are logged with the user ID.

Set `WUZAPI_SOCKET_RECOVERY=false` or pass `-socketrecovery=false` to disable this
fallback (enabled by default). The environment variable overrides the flag.
Explicit disconnect, logout, and user deletion stop recovery. No background
health polling is added; subsequent send failures can trigger another attempt
after the cooldown if recovery fails.

### App state recovery

WhatsApp syncs chat settings (unread, mute, archive, pin, star, labels) between
devices as app state collections. When a collection fails verification (for example
`mismatching LTHash`), it stays broken and writes to it, such as `/chat/unread` or
`/chat/archive`, fail with `409 conflict`. WuzAPI now repairs it: after a failed
incremental sync it runs a full resync of that collection (at most once per hour),
and if a full sync fails it asks the primary phone for a fresh copy of the
collection (at most once every six hours). The phone only answers while WhatsApp is
open on it, so writes can keep failing until then. Each step is logged with the user
ID and collection. Cooldowns are kept in memory per session and reset when a
recovery completes.

Set `WUZAPI_APPSTATE_RECOVERY=false` or pass `-appstaterecovery=false` to disable it
(enabled by default). The environment variable overrides the flag.

If the phone never repairs a collection, `POST /session/appstate/reset` asks it to
reset that collection as a last resort. This logs out every linked device of the
account, which must then be linked again; it is never sent automatically. See
[API.md](API.md#reset-app-state-collections).

### RabbitMQ Integration
WuzAPI supports sending WhatsApp events to a RabbitMQ queue for global event distribution. When enabled, all WhatsApp events will be published to the specified queue regardless of individual user webhook configurations.

Set these environment variables to enable RabbitMQ integration:

```
RABBITMQ_URL=amqp://guest:guest@localhost:5672
RABBITMQ_QUEUE=whatsapp  # Optional (default: whatsapp_events)
```

When enabled:

* All WhatsApp events (messages, presence updates, etc.) will be published to the configured queue regardless of event subscritions for regular webhooks
* Events will include the userId and instanceName
* This works alongside webhook configurations - events will be sent to both RabbitMQ and any configured webhooks
* The integration is global and affects all instances

### Webhook TLS verification

By default, webhook deliveries do not verify the receiver's TLS certificate, so
existing deployments that post to receivers with self-signed certificates keep
working. Without verification, anyone on the network path can impersonate the
receiver and read or alter every event. Set `WUZAPI_WEBHOOK_VERIFY_TLS=true` (or
`-webhookverifytls`) to verify certificates against the system's trusted roots;
`.env.sample` enables it for new installations. A receiver with a self-signed or
private CA certificate then needs that CA in the container's or host's trust store.

### Webhook Security with HMAC

WuzAPI supports HMAC signatures for webhook verification:

* **Per-instance HMAC**: Configure unique HMAC keys for each user instance
* **Global HMAC**: Set a global HMAC key via `WUZAPI_GLOBAL_HMAC_KEY` environment variable
* **Signature Header**: All signed webhooks include `x-hmac-signature` header
* **Key Security**: HMAC keys are never exposed after configuration

**Priority**: Instance HMAC > Global HMAC > No signature

Configure HMAC keys via the Dashboard or using the `/session/hmac/config` API endpoints.

#### Key configuration options:

* WUZAPI_ADMIN_TOKEN: Required - Authentication token for admin endpoints
* TZ: Optional - Timezone for server operations (default: UTC)
* PostgreSQL-specific options: Only required when using PostgreSQL backend
* RabbitMQ options: Optional, only required if you want to publish events to RabbitMQ

### Docker Configuration

When using Docker Compose, `docker-compose.yml` automatically loads environment variables from a `.env` file when available. However, `docker-compose-swarm.yaml` uses `docker stack deploy`, which does not automatically load from `.env` files. Variables in the swarm file will only be substituted if they are exported in the shell environment where the deploy command is run. For managing secrets in Swarm, consider using Docker secrets.

The Docker configuration will:
1. First load variables from the `.env` file (if present and supported)
2. Use default values as fallback if variables are not defined
3. Override with any variables explicitly set in the `environment` section of the compose file

**Key differences for Docker deployment:**
- Set `DB_HOST=db` instead of `localhost` to connect to the PostgreSQL container
- The `WUZAPI_PORT` variable controls the external port mapping in `docker-compose.yml`
- In swarm mode, `WUZAPI_PORT` configures the Traefik load balancer port

**Note:** The `.env` file is already included in `.gitignore` to avoid committing sensitive information to your repository.

## Usage

To interact with the API, you must include the `Authorization` header in HTTP requests, containing the user's authentication token. You can have multiple users (different WhatsApp numbers) on the same server.  

* A Swagger API reference at [/api](/api)
* A sample web page to connect and scan QR codes at [/login](/login)
* A fully featured Dashboard to create, manage and test instances at [/dashboard](dashboard)

Message send endpoints accept full phone-number, LID (`@lid`), and group JIDs where supported, in addition to international phone digits. Preserve the full chat JID when replying. See [message destinations and stdio examples](API.md#message-destinations-phone) for resolution rules and unsupported formats.

## Web messaging client

Open **`/client/`** on your WuzAPI server for the Svelte web client: chats,
contacts, groups, paginated history, attachments, voice recording and playback.
Sign in with a user token and enable history in client settings to receive
messages through polling. Browser recordings require HTTPS (or localhost) and
FFmpeg with libopus on the server. Built assets are included; Node.js is only
needed to rebuild the interface. See [client setup, development and limits](webclient/README.md).

## ADMIN Actions

You can list, add and remove users using the admin endpoints. For that you must use the WUZAPI_ADMIN_TOKEN in the Authorization header

Then you can use the /admin/users endpoint with the Authorization header containing the token to:

- `GET /admin/users` - List all users
- `POST /admin/users` - Create a new user
- `DELETE /admin/users/{id}` - Remove a user

The JSON body for creating a new user must contain:

- `name` [string] : User's name 
- `token` [string] : Security token to authorize/authenticate this user
- `webhook` [string] : URL to send events via POST (optional)
- `events` [string] : Comma-separated list of events to receive (required) - Valid events are: "Message", "ReadReceipt", "Presence", "HistorySync", "ChatPresence", "All"
- `expiration` [int] : Expiration timestamp (optional, not enforced by the system)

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
  - `pathStyle` (boolean): Use path style addressing.
  - `publicURL` (string): Public URL for accessing files.
  - `mediaDelivery` (string): Media delivery type (`base64`, `s3`, or `both`).
  - `retentionDays` (integer): Number of days to retain files.

If you omit `proxyConfig` or `s3Config`, the user will be created without proxy or S3 integration, maintaining full backward compatibility.

## API reference 

API calls should be made with content type json, and parameters sent into the
request body, always passing the Token header for authenticating the request.

Check the [API Reference](https://github.com/asternic/wuzapi/blob/main/API.md)

## Updating the upstream whatsmeow library

> [!CAUTION]
> This section is intended for maintainers and developers. Regular users should use the whatsmeow version pinned in `go.mod` and should not upgrade it as part of the normal installation or build process.

WuzAPI uses [whatsmeow](https://github.com/tulir/whatsmeow) to communicate with WhatsApp. Its upstream API can introduce breaking changes, so upgrading to the latest version may cause WuzAPI to stop compiling or working correctly until its code is adapted.

Perform upgrades in a development branch, review the resulting `go.mod` and `go.sum` changes, and verify that WuzAPI builds and its tests pass before deploying the update:

```bash
go get -u go.mau.fi/whatsmeow@latest
go mod tidy
go test ./...
go build .
```

## Contributors

<!-- CONTRIBUTORS:START -->

<table><tr>
<td align="center">
    <a href="https://github.com/asternic">
      <img src="https://avatars.githubusercontent.com/u/25182694?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>asternic</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/cleitonme">
      <img src="https://avatars.githubusercontent.com/u/12551230?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>cleitonme</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/guilhermejansen">
      <img src="https://avatars.githubusercontent.com/u/52773109?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>guilhermejansen</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/LuizFelipeNeves">
      <img src="https://avatars.githubusercontent.com/u/14094719?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>LuizFelipeNeves</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/WellingtonFonseca">
      <img src="https://avatars.githubusercontent.com/u/25608175?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>WellingtonFonseca</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/ThiagoBauken">
      <img src="https://avatars.githubusercontent.com/u/107090829?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>ThiagoBauken</b></sub>
    </a>
  </td>
</tr><tr>
<td align="center">
    <a href="https://github.com/xenodium">
      <img src="https://avatars.githubusercontent.com/u/8107219?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>xenodium</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/marceloangelim">
      <img src="https://avatars.githubusercontent.com/u/82295660?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>marceloangelim</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/bernardoruz">
      <img src="https://avatars.githubusercontent.com/u/52004517?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>bernardoruz</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/AntonKun">
      <img src="https://avatars.githubusercontent.com/u/59668952?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>AntonKun</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/ramon-victor">
      <img src="https://avatars.githubusercontent.com/u/13617054?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>ramon-victor</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/vitorsilvalima">
      <img src="https://avatars.githubusercontent.com/u/9752658?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>vitorsilvalima</b></sub>
    </a>
  </td>
</tr><tr>
<td align="center">
    <a href="https://github.com/Piahn">
      <img src="https://avatars.githubusercontent.com/u/132025108?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>Piahn</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/eliasmeireles">
      <img src="https://avatars.githubusercontent.com/u/13203692?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>eliasmeireles</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/netrixken">
      <img src="https://avatars.githubusercontent.com/u/9066682?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>netrixken</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/luizrgf2">
      <img src="https://avatars.githubusercontent.com/u/71092163?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>luizrgf2</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/andreydruz">
      <img src="https://avatars.githubusercontent.com/u/976438?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>andreydruz</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/devLucasMoraes">
      <img src="https://avatars.githubusercontent.com/u/104109951?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>devLucasMoraes</b></sub>
    </a>
  </td>
</tr><tr>
<td align="center">
    <a href="https://github.com/RuanAyram">
      <img src="https://avatars.githubusercontent.com/u/16547662?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>RuanAyram</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/pedroafonso18">
      <img src="https://avatars.githubusercontent.com/u/157052926?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>pedroafonso18</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/Alg0rix">
      <img src="https://avatars.githubusercontent.com/u/53804949?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>Alg0rix</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/igortrinidad">
      <img src="https://avatars.githubusercontent.com/u/13478652?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>igortrinidad</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/chrsmendes">
      <img src="https://avatars.githubusercontent.com/u/77082167?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>chrsmendes</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/claytonhmagalhaess">
      <img src="https://avatars.githubusercontent.com/u/47343472?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>claytonhmagalhaess</b></sub>
    </a>
  </td>
</tr><tr>
<td align="center">
    <a href="https://github.com/gusnips">
      <img src="https://avatars.githubusercontent.com/u/981265?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>gusnips</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/jeffersonfelixdev">
      <img src="https://avatars.githubusercontent.com/u/3003222?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>jeffersonfelixdev</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/My-con">
      <img src="https://avatars.githubusercontent.com/u/123265027?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>My-con</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/guna64">
      <img src="https://avatars.githubusercontent.com/u/21063937?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>guna64</b></sub>
    </a>
  </td>
<td align="center">
    <a href="https://github.com/paul-lestyo">
      <img src="https://avatars.githubusercontent.com/u/51690314?v=4" width="100px;" style="border-radius:50%;"/><br />
      <sub><b>paul-lestyo</b></sub>
    </a>
  </td>
</tr></table>

<!-- CONTRIBUTORS:END -->

## Clients

- [wuzapi TypeScript / Node Client](https://github.com/gusnips/wuzapi-node)

## Chat and contact change notifications

For CRM/helpdesk integrations, subscribe to `Archive`, `Pin`, `Mute`, `Star`,
`DeleteChat`, `ClearChat`, `MarkChatAsRead`, `DeleteForMe`, `Contact`, `PushName`,
and `BusinessName`, or use `All`. Existing `All` subscribers receive these new
event types. Delivery uses the existing webhook, RabbitMQ, or stdio path.
Full-sync snapshot actions are excluded; these events report incremental changes
and do not automatically rewrite WuzAPI's local message history.

`WUZAPI_IGNORE_GROUP_EVENTS=true` filters group-scoped changes. With
`WUZAPI_SKIP_CONTACTS=true`, `PushName` and `BusinessName` are normally absent
because the no-op contact store does not report name changes; live `Contact`
and chat-setting events can still be delivered. See
[chat and contact event details](API.md#chat-and-contact-change-events).

## Contact data minimization

By default, whatsmeow stores each linked account's address book (saved contact
names, push names, business names and redacted phones) and per-chat settings
(muted, pinned, archived) as WhatsApp syncs them. Set `WUZAPI_SKIP_CONTACTS=true`
or pass `-skipcontacts` to keep that data out of the database, for example to
follow data minimization under privacy laws such as LGPD or GDPR. Direct and
group messaging do not depend on the saved contact list.

Both supplied Docker Compose and Swarm configurations forward
`WUZAPI_SKIP_CONTACTS` to the application container, defaulting to `false`.
Set it in the deployment environment (or the Compose `.env` file) before
recreating the service.

With the option enabled, `GET /user/contacts` returns an empty contact map.
Names obtained from the saved contact store are unavailable; names supplied in
live messages can still appear in events. Rows stored before the option was
enabled are not removed. A `history` of 0 and `-skipmedia` separately disable
application message-history writes and automatic incoming-media downloads;
these settings do not redact webhooks, disable external event delivery, or
remove existing data.

**Status broadcasts:** with this option enabled, sending to `status@broadcast`
with WhatsApp privacy set to all contacts or a contact-exclusion list cannot
resolve recipients from the discarded address book. The recipient list can
contain only the linked account itself, so a successful send does not mean its
contacts received the status. Keep contact storage enabled if you rely on these
status audiences. An explicit WhatsApp status-privacy whitelist is resolved
separately by whatsmeow.

## Pairing history sync

`days_to_sync_history` requests a full history window from WhatsApp when linking
an account. Set it through `POST /admin/users`, `PUT /admin/users/{id}`, or
`POST /session/history` **before starting pairing**:

```json
{"history": 1000, "days_to_sync_history": 30}
```

The dashboard exposes the same setting when creating a user and in History
Configuration. The session configuration endpoint works without an active WhatsApp
client. Its omitted fields are preserved; sending `days_to_sync_history: 0`
restores WhatsApp's default sync behavior. Values from 0 through 365 are accepted.
Admin user responses and `GET /session/status` expose the saved value.

Sync days and `history` are separate settings: `history` is the local per-chat
message retention count, not a number of days. A value of 0 disables local
persistence for live, outgoing, and HistorySync messages without suppressing
HistorySync webhooks. Positive limits apply to each chat across those sources.
Enforcing the limit walks the whole chat, so with large limits it can slow saves
down: `WUZAPI_HISTORY_TRIM_INTERVAL=100` runs it on every 100th saved message
for each user and chat independently, instead of every message (default 1).
Counters are kept in memory and reset on restart. A chat can exceed its limit
between trims; if it stops receiving messages, the excess remains until a future
save triggers a trim. Use the default of 1 to enforce the limit on every save.
The requested window is sent in that user's pairing payload; WhatsApp and the phone determine which messages are
available. Incoming batches use the existing `HistorySync` processing and webhooks.
Zero sync days does not suppress WhatsApp's normal history events.

Changes apply on the next **new pairing**, not an ordinary reconnect. If a QR has
already been issued, restart the pairing flow after saving. For an already linked
account, the explicit `GET /session/history` endpoint remains available for
message-based history requests; changing sync days alone does not backfill it.
Both SQLite and PostgreSQL are supported, with existing accounts defaulting to 0.

## Star History

<a href="https://www.star-history.com/?type=date&repos=asternic%2Fwuzapi">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/chart?repos=asternic/wuzapi&type=date&theme=dark&legend=top-left&sealed_token=btZMq-H0d-DBRgXRdFTBx24bZ3x6oVGnSTwAk6DEM19J5wiWYhsN20SekiMRIbFaEkIhmwM5_SyQKT1QTvNVYF9QAaFLdvvPPEq7Y7dvZ34MoKnKNXyXlQgerN1ag_hYzp9RGYAywggEXDxTESW-asFZnacNcBq7LvO4XhspFm-KflmgBomjG_czi8vR" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/chart?repos=asternic/wuzapi&type=date&legend=top-left&sealed_token=btZMq-H0d-DBRgXRdFTBx24bZ3x6oVGnSTwAk6DEM19J5wiWYhsN20SekiMRIbFaEkIhmwM5_SyQKT1QTvNVYF9QAaFLdvvPPEq7Y7dvZ34MoKnKNXyXlQgerN1ag_hYzp9RGYAywggEXDxTESW-asFZnacNcBq7LvO4XhspFm-KflmgBomjG_czi8vR" />
   <img alt="Star History Chart" src="https://api.star-history.com/chart?repos=asternic/wuzapi&type=date&legend=top-left&sealed_token=btZMq-H0d-DBRgXRdFTBx24bZ3x6oVGnSTwAk6DEM19J5wiWYhsN20SekiMRIbFaEkIhmwM5_SyQKT1QTvNVYF9QAaFLdvvPPEq7Y7dvZ34MoKnKNXyXlQgerN1ag_hYzp9RGYAywggEXDxTESW-asFZnacNcBq7LvO4XhspFm-KflmgBomjG_czi8vR" />
 </picture>
</a>

## License

Copyright &copy; 2026 Nicolás Gudiño and contributors

[MIT](https://choosealicense.com/licenses/mit/)

Permission is hereby granted, free of charge, to any person obtaining a copy of
this software and associated documentation files (the "Software"), to deal in
the Software without restriction, including without limitation the rights to
use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies
of the Software, and to permit persons to whom the Software is furnished to do
so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

## Icon Attribution

[Communication icons created by Vectors Market -
Flaticon](https://www.flaticon.com/free-icons/communication)

## Legal

This code is in no way affiliated with, authorized, maintained, sponsored or
endorsed by WhatsApp or any of its affiliates or subsidiaries. This is an
independent and unofficial software. Use at your own risk.

## Cryptography Notice

This distribution includes cryptographic software. The country in which you
currently reside may have restrictions on the import, possession, use, and/or
re-export to another country, of encryption software. BEFORE using any
encryption software, please check your country's laws, regulations and policies
concerning the import, possession, or use, and re-export of encryption
software, to see if this is permitted. See
[http://www.wassenaar.org/](http://www.wassenaar.org/) for more information.

The U.S. Government Department of Commerce, Bureau of Industry and Security
(BIS), has classified this software as Export Commodity Control Number (ECCN)
5D002.C.1, which includes information security software using or performing
cryptographic functions with asymmetric algorithms. The form and manner of this
distribution makes it eligible for export under the License Exception ENC
Technology Software Unrestricted (TSU) exception (see the BIS Export
Administration Regulations, Section 740.13) for both object code and source
code.

### Message history edits

`/chat/history` returns stored events, newest first, rather than the current state of
each message. Both live and HistorySync edits are stored as separate `edit` rows:
`message_id` identifies the edit, `quoted_message_id` identifies its target, and
`text_content` contains the replacement text or caption, including an empty caption.
The original message stays unchanged. Consumers must apply edits to their targets;
use the protocol message's `timestampMS` in `datajson` to order successive edits when
available, since database timestamps record insertion time, including HistorySync.
A limited response can include an edit without the original message.

### Message send time

Each `/chat/history` row has two times. `timestamp` is when WuzAPI stored the row, so
every message from a HistorySync gets the sync time. `sent_at` is when the message was
sent, as reported by WhatsApp: the message's own timestamp for live and HistorySync
messages, and the server timestamp of the send response for messages sent through the
API. It is omitted when unknown, including for rows stored before the field existed.
Results are still ordered by `timestamp`.

PostgreSQL stores `sent_at` as `TIMESTAMPTZ` to preserve the instant across time
zones. The upgrade treats existing timezone-less values as UTC, preserving their
previous API interpretation. Values written by older versions running outside UTC
may already be shifted; the discarded offset cannot be recovered automatically.

Previously imported `unknown` edits are repaired when redelivered. This does not
backfill existing history or recover events that WhatsApp does not redeliver.

### Recovering an instance with ambiguous device ownership

If deleting an instance fails because several stored WhatsApp devices match the account, the admin dashboard offers **Delete and preserve devices** after the normal deletion confirmation. The second confirmation explains that the instance, message history and files will be removed, while all WhatsApp credentials remain stored and devices stay linked to the phone. Canceling leaves the instance in place; other deletion errors do not offer this recovery action.

Administrators can also call `DELETE /admin/users/{id}/preserve-devices` with the admin `Authorization` header, or use stdio:

```json
{"jsonrpc":"2.0","id":"recovery-1","method":"admin.users.delete.preserve_devices","params":{"userId":"INSTANCE_ID","adminToken":"ADMIN_TOKEN"}}
```

This recovery stops the instance without remote logout and preserves every stored device, without choosing among candidates. It requires no manual database edits. To use the number again, create a new instance and pair it again so exact device ownership is recorded. Cleanup of orphaned WhatsApp credentials is separate. See [deletion API and recovery responses](API.md#delete-user) for details and failure behavior.

### Experimental inbound WhatsApp calls over SIP

SIP schema migrations use IDs 1001–1004, separate from main's migrations.
On upgrades from earlier SIP builds, the legacy migration records 18–21 are
recognized by their exact SIP names and moved transactionally to the new IDs.
Routes, call limits, outbound permissions, and encrypted SIP credentials are
preserved. Back up the database before the first startup after this upgrade;
returning to an older SIP build requires restoring its pre-upgrade database
snapshot. Migration 18 from main still enforces user-token uniqueness; see
[the token uniqueness upgrade notes](#user-token-uniqueness-upgrade) if the
existing database contains duplicate tokens.

WuzAPI forwards incoming one-to-one WhatsApp voice calls to a SIP PBX using the
account's existing linked device. Asterisk can deliver the calls to WebPhone PRO,
a regular SIP phone, or a group of extensions. The caller ID uses the WhatsApp
phone number and cached profile name when available, with `WhatsApp` as the
fallback display name.

#### Call engine dependency

The gateway imports `github.com/purpshell/meowcaller`. A `replace` in
`go.mod` pins the Asternic fork to an exact commit so builds reproduce the
tested relay election, inbound acceptance and per-device encryption rejection
behavior. Keep the fork patches together on an integration branch and update
the pinned commit only after testing.

To return to upstream, select a revision containing the required fixes and
compatible with the pinned whatsmeow version, remove the replacement, and
update the upstream requirement. Run the Go checks and verify inbound/outbound
audio, simultaneous calls, hold/resume, cancellation and the linked-device
encryption rejection case before switching deployments.

#### WuzAPI configuration

For this example, WuzAPI runs at `192.0.2.20` and Asterisk at `192.0.2.10`.
Replace both documentation addresses with addresses reachable in your deployment.
Add this to the WuzAPI `.env` and restart the service:

```dotenv
WUZAPI_SIP_LOCAL=192.0.2.20:52070
WUZAPI_SIP_MAX_CALLS=32
```

In the admin dashboard, open the account's **SIP Gateway** settings, enable the
route, and enter `sip:wa-in@192.0.2.10:5060`. Save, then use **Disconnect → Connect**
on that account to load the settings and preserve its linked device.
The same settings are available through the [admin API and stdio](API.md#sip-gateway-per-account).
A saved route takes precedence over the optional startup map
`WUZAPI_SIP_TARGETS='{"USER_ID":"sip:wa-in@192.0.2.10:5060"}'`.

Accounts share one SIP/UDP listener. Each call uses its own ephemeral RTP/UDP
port. Set **Maximum simultaneous calls** per account (1–32, default 2).
`WUZAPI_SIP_MAX_CALLS` caps the total across all accounts (default 32).
For example, a global limit of 100 and a per-account limit of 1 allow up to
100 accounts to receive one gateway call each, subject to the host's media capacity. Ringing and held calls also occupy slots. Existing limits
saved by earlier pilot builds are preserved.

The listener IP must be assigned to a local IPv4 interface. WuzAPI advertises
that same IP for media. Use directly reachable addresses or a VPN between the
servers. SIP and RTP on this leg are unencrypted. Restrict UDP access to the
peer server's IP. Allow the SIP ports and the RTP ports each server advertises
in SDP. Asterisk uses its configured RTP range, while WuzAPI uses the OS
ephemeral UDP range. Asterisk and WuzAPI on the same host can use loopback
addresses if Asterisk listens there.

#### Asterisk PJSIP example

Add these sections to the active PJSIP configuration. For a PBX that generates
its configuration, use the supported custom include files.

```ini
[wuzapi-wa]
type=endpoint
context=from-wuzapi-wa
disallow=all
allow=ulaw
direct_media=no
moh_passthrough=no

[wuzapi-wa-identify]
type=identify
endpoint=wuzapi-wa
match=192.0.2.20/32
```

The `match` address is the source IP **as seen by Asterisk**. Keep the WebPhone
or SIP extension registered to Asterisk and use this example in the dialplan.
Replace `6001` with your test extension:

```ini
[from-wuzapi-wa]
exten => wa-in,1,NoOp(Inbound WhatsApp call)
 same => n,Dial(PJSIP/6001,15)
 same => n,Hangup()
```

Keep the call unanswered until an operator picks up. For example, avoid
`Answer()` or voicemail before `Dial()`. With `moh_passthrough=no`, Asterisk
handles phone hold/resume and sends music on hold to WuzAPI as RTP. The phone's
mute button silences its microphone locally. This pilot handles incoming audio
and delegates hold to Asterisk. The gateway leg has no mid-dialog SDP renegotiation.

After saving the PBX configuration:

```sh
sudo asterisk -rx 'pjsip reload'
sudo asterisk -rx 'dialplan reload'
sudo asterisk -rx 'pjsip show endpoint wuzapi-wa'
sudo asterisk -rx 'dialplan show from-wuzapi-wa'
sudo asterisk -rx 'pjsip show contacts'
```

Confirm the endpoint shows the expected identify match and the test phone is
registered. If Asterisk logs `No matching endpoint found`, compare the source
IP in that log with `match` and verify the identify section loaded.
See the [Asterisk PJSIP troubleshooting guide](https://docs.asterisk.org/Configuration/Channel-Drivers/SIP/Configuring-res_pjsip/Asterisk-PJSIP-Troubleshooting-Guide/).

#### SIP authentication on a shared localhost PBX

When WuzAPI and other SIP clients use `127.0.0.1`, a broad IP identify match
can assign their requests to the same endpoint. Configure the account's
**SIP authentication username** and **SIP authentication password** in the
dashboard, save, and reconnect. An empty password field preserves the existing
password. Select **Clear saved SIP credentials** to remove both fields.
Set a persistent `WUZAPI_GLOBAL_ENCRYPTION_KEY` before saving passwords.

For example, set username `wuzapi-wa` and create this Asterisk endpoint and
auth object. Replace the example password in both WuzAPI and Asterisk.

```ini
[wuzapi-wa]
type=endpoint
context=from-wuzapi-wa
disallow=all
allow=ulaw
direct_media=no
moh_passthrough=no
identify_by=auth_username
auth=wuzapi-wa-auth

[wuzapi-wa-auth]
type=auth
auth_type=userpass
username=wuzapi-wa
password=EXAMPLE_PASSWORD
```

Remove the `wuzapi-wa-identify` section matching all localhost traffic.
Ensure `auth_username` is included in the existing global
`endpoint_identifier_order` setting. For example,
`auth_username,ip,username,anonymous` preserves the common identifier types.
Apply this to the existing global configuration using your PBX's supported
customization mechanism. Keep the endpoint name and authentication username
equal in this example so Asterisk can identify the authenticated request.
The initial request may receive 401. WuzAPI retries with Digest credentials
and retains the WhatsApp caller ID in the From header.

Use `pjsip show identifiers` and `pjsip show endpoint wuzapi-wa` to inspect
the active configuration. Verify existing SIP registrations after changing
global identification order.
See [Asterisk identification and authentication settings](https://docs.asterisk.org/Latest_API/API_Documentation/Module_Configuration/res_pjsip/).

#### Verify the route

1. Call the linked WhatsApp account, answer from the SIP phone, and check the
   caller ID and audio in both directions.
2. Try hold/resume and mute. For concurrency, route to a group with two
   available phones and answer two calls to the same WhatsApp account. Check
   that holding or ending either call leaves the other conversation intact.
3. Repeat with the destination unregistered or unanswered. WhatsApp should
   remain unanswered. Restore the destination and verify that the next call
   can ring without restarting WuzAPI.

If the phone rings but audio is one-way, compare the SDP addresses and ports
with the RTP seen on both hosts. In WuzAPI, `first RTP decoded from relay`
indicates audio decoded from WhatsApp. With `LOG_LEVEL=debug`,
`Sent first RTP packet to Asterisk` shows the address used for the SIP media leg.

#### Pilot outbound WhatsApp calls from Asterisk

Enable **Allow outgoing WhatsApp calls from this PBX** in the account's
SIP Gateway settings, save, and reconnect the session. The SIP target host
authorizes the PBX source IP. For a hostname, WuzAPI resolves its IPv4 addresses
when the session starts. Keep the outbound dialplan accessible to authorized
extensions and restrict SIP ingress at the firewall. Inbound and outbound calls
share the account and process limits.

When exactly one attached outbound account matches the PBX IP, send
`wa-NUMBER`. If several accounts use the same PBX, configure the dialplan
to send `wa-USER_ID-NUMBER` so the account is selected explicitly even when
other accounts disconnect. An ambiguous unqualified request returns SIP 484.

For a PBX that already has the `wuzapi-wa` PJSIP endpoint from the inbound
example, add this to an authorized internal context. Use your installation's
custom dialplan include or a custom outbound route:

```ini
exten => _88X.,1,NoOp(Outbound WhatsApp call)
 same => n,Dial(PJSIP/wuzapi-wa/sip:wa-${EXTEN:2}@192.0.2.20:52070,35)
 same => n,Hangup()
```

Replace the host and port with the WuzAPI listener. Dial `88` followed by
the international number in digits, including the country code. For example,
`8854911555913934` sends `wa-5491155913934` to WuzAPI. The PBX leg uses
SIP/UDP and PCMU. Verify ringing, bidirectional audio, cancellation before
answer and hangup from both ends. For the first test use a private network and
one extension.
