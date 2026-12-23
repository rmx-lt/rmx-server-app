# Server-App (rmx-server-app)

The backend and web app of **Blade of Grass**, an open-source robotic lawn mower
(Go backend, React frontend). Today it serves login and sessions, a WebSocket
for the browser, firmware images and path files to the mower over MQTT
(see [Firmware over MQTT](#firmware-over-mqtt)), what the mower reports (state,
metric catalogues, telemetry, events; see [Mower ingest](#mower-ingest)), the
commands, live driving and monitor streams it sends the mower (see
[Mower commands](#mower-commands)), and the web app: the planning workbench ported
from blade-terminal (see [Web app](#web-app)); the other mower features build on that.

The stack: a Go server (`net/http`, pgx, goose, paho.golang,
coder/websocket), a TypeScript + React client on Bun's bundler, TimescaleDB,
Mosquitto, GitHub Actions, images on GHCR. The server was written in Rust first
and ported to Go in November 2026, when the backend language was decided
(rmx-server-app#24).

## Contents

- [How it works](#how-it-works)
- [Firmware over MQTT](#firmware-over-mqtt)
- [Mower ingest](#mower-ingest)
- [Mower commands](#mower-commands)
- [Login and sessions](#login-and-sessions)
- [Certificates by one-time code](#certificates-by-one-time-code)
- [Planning API](#planning-api)
- [Web app](#web-app)
- [Driving the mower](#driving-the-mower)
- [Repository layout](#repository-layout)
- [Local development](#local-development)
- [Tests and checks](#tests-and-checks)
- [CI/CD](#cicd)
- [Deployment](#deployment) (contract for the VPS side)
- [License](#license)

## How it works

```
browser ──HTTPS/WSS :443──▶ Caddy ──▶ rmx-server :8080 ──▶ TimescaleDB
          /api, /ws                         ▲
                                            │ mqtt:1883 (plain, internal)
device ──MQTT over TLS :8883──────────▶ Mosquitto
```

This is the production layout: **browsers never speak MQTT**. Only devices
(the mowers) and the server do, directly with Mosquitto on 8883;
Caddy only renews the certificate Mosquitto uses. Browsers talk to the server
over HTTPS and its WebSocket, with their session.

- **HTTPS**: login and logout under `/api/auth`, the user's maps
  and settings under `/api/maps` and `/api/settings` (see [Planning API](#planning-api)), the
  devices under `/api/devices` (see [Mower ingest](#mower-ingest)), their commands
  and monitor streams (see [Mower commands](#mower-commands)), `/health`,
  and the built client at `/`.
- **WSS**: `/ws`, JSON request/response with a `request_id`, plus messages the
  server pushes. Requests: `ping`, the device requests of
  [Mower ingest](#mower-ingest), and live driving and monitor streams of
  [Mower commands](#mower-commands); the connection (session check, keep-alive,
  close codes) is what later features build on.
- **MQTT** (devices): the server keeps a retained `online`/`offline` on
  `mower/status/server`, is the only publisher of commands and live-driving
  setpoints (see [Mower commands](#mower-commands)), serves firmware images and
  path files as binary chunks (see [Firmware over MQTT](#firmware-over-mqtt)),
  and stores what each mower publishes under `mower/<name>/…` (see [Mower ingest](#mower-ingest)).
- **Login**: the app's own login page and server-side sessions in a cookie
  protect the API and the WebSocket (see
  [Login and sessions](#login-and-sessions)).

### Database

Migrations: `migrations/` (goose, embedded in the binary, run at server start).
A database the earlier Rust version migrated with sqlx is adopted on the first
start: its versions are copied from `_sqlx_migrations` into goose's table, which
stays, so nothing runs twice.

The background jobs of TimescaleDB (compression and retention) stand still while
migrations run, and start again after them. A retention job that reads its table while a
migration drops it crashes with a segmentation fault. PostgreSQL then
closes all connections of all databases and restarts. TimescaleDB 2.30.2 and 2.32.3 have this fault
(https://github.com/rmx-lt/rmx-server-app/issues/251). So drop a table that has a policy
only in a migration, never by hand while the jobs run. The user of `DATABASE_URL`
must be a superuser, because only a superuser can stop the jobs.

| Table | Kind | Columns |
|---|---|---|
| `users` | plain table | `id`, `username` (lower case, unique), `password_hash` (Argon2id PHC string), `created_at`, `password_changed_at` |
| `sessions` | plain table | `id_hash` (SHA-256 of the cookie token), `user_id` (→ users, cascade), `created_at`, `last_seen_at`, `expires_at`, `user_agent` |
| `maps` | plain table | `id`, `user_id` (→ users, cascade), `name` (1–100 characters), `revision` (starts at 1, +1 per save), `doc` (JSONB: the map's zones, with their areas, and geo anchor, see [Planning API](#planning-api)), `created_at`, `updated_at` |
| `user_settings` | plain table | `user_id` (→ users, cascade), `key`, `value` (JSONB), `updated_at`; primary key `user_id` + `key` |
| `devices` | plain table | `name` (primary key; the device name from the topics), `first_seen_at`, `last_seen_at`, `status` (`online` / `offline` / null), `status_at`, `boot` and `boot_seen_at` (last boot counter seen in any message), `state` (JSONB: the last state message as published) and `state_received_at` |
| `catalogue_parts` | plain table | every catalogue message as received: `device`, `part` (`index` or a part name), `revision`, `doc` (JSONB), `received_at`; primary key `device` + `part` |
| `catalogues` | plain table | the catalogue in use per `device`: `revision`, `doc` (JSONB), `updated_at` |
| `device_events` | plain table | events: `device`, `boot`, `seq`, `time`, `event`, `data` (JSONB: the other fields), `received_at`; primary key `device` + `boot` + `seq` |
| `metric_latest` | plain table | the newest value per `device` + `metric`: `time`, `boot`, `value` (null: not known) |
| `commands` | plain table | the commands the server sent: `id` (primary key), `device`, `cmd`, `params` (JSONB, **never a secret**), `state` (`sent`, `accepted`, `done`, `failed`, `unknown`), `error`, `message`, `result` (JSONB), `attempts` (1 to 4), `requested_by`, `created_at`, `updated_at`, `finished_at`. The monitor keep-alives are not stored |
| `ntrip_sent` | plain table | per `device`: a keyed fingerprint of the caster settings that the mower acknowledged (not the password, and it cannot be turned back into it), `sent_at` |
| `mower_certs` | plain table | every login certificate that the app signed: `id`, `serial` (hex), `name`, `pem` (public: the certificate and the signing certificate), `not_before`, `not_after`, `approved_by`, `approved_at`, `collected_at`, `link_until` (end of the link certificate given with it), `online_at`, `used_at`, `revoked_at`. See [Certificates by one-time code](#certificates-by-one-time-code) |
| `mower_codes` | plain table | the open one-time codes: `public_key` of the mower (primary key), `device_hash` (SHA-256 of the device code), `user_code`, `ends_at`, `cert` (→ `mower_certs`, null before the approval) |
| `mower_logs` | plain table | log lines: `device`, `boot`, `line` (its number since the start), `uptime`, `time`, `estimated` (the server worked the time out), `level`, `part`, `text`, `received_at`; primary key `device` + `boot` + `line`. Kept for 14 days. See [Logs and crash reports](#logs-and-crash-reports) |
| `crash_reports` | plain table | per `device` and `sha256`: `size`, `elf_sha256`, `task`, `reason`, `boot`, `reported_at`, `downloads` (when downloads of the last 24 hours began), `received_at` and `data` (bytea; both null while only the mower has the report), `secrets_removed` |
| `mower_geometry` | plain table | per `device`: `source` (`mower` or `default`), `doc` (JSONB: the geometry), `firmware` (of the last answer), `updated_at`, `edited_by`. See [Geometry](#geometry) |
| `paths` | plain table | the path files the mower downloads: `id` (primary key; the path id of [Mower-Protocol](Mower-Protocol) §11), `doc` (bytea, the file's bytes exactly as the mower gets them, at most 1 MiB), `size` and `sha256` (both generated from `doc`, so they cannot disagree with it), `created_at` |
| `firmware_images` | plain table | `version` (primary key, from the image), `size`, `sha256`, `image` (bytea, stored without compression, so that a chunk is read alone), `notes`, `uploaded_at`, `uploaded_by`. See [Firmware versions](#firmware-versions) |
| `upload_tokens` | plain table | `name` (primary key), `token_hash` (SHA-256 of the token), `created_at`, `last_used_at` |
| `telemetry` | hypertable | `time`, `device`, `metric`, `boot`, `value` (double): one row per known value; daily chunks, compressed after a day, no retention policy yet |

The first migrations still create the old `records` and `record_events`
tables; a later one drops them, so every database runs the same sequence.
`20261222000000_one_device.sql` drops everything the server stored about the
mowers and creates the tables again without a column for the board.

### Wire protocol

All browser types are defined once in Go (`internal/api`, one file per
domain) and generated for TypeScript by `cmd/gen-ts` into
`web/src/data/api/generated/`, one file per type. Device payloads (MQTT) are
not in `internal/api`: they live in their domain's `mqtt.go`.

**Why generated, and why committed:** the Go types are the single source of
truth. Structs and enums are read by reflection and the doc comments from the
source; unions (`Request`, `RpcResult`, `RpcData`, `ServerMessage`) come from the table in `internal/api/union.go`, which also
drives the JSON codec, so the two cannot drift apart. The generated files are
committed so the web app builds without a Go toolchain (the Bun stage in the
Dockerfile, the client CI job). CI regenerates them and fails if the committed
copy is stale. After changing a type: `go run ./cmd/gen-ts`, then commit the
changed files.

REST:

| Method | Path | Body | Response |
|---|---|---|---|
| POST | `/api/auth/login` | `{"username", "password"}` | 200 `{"username"}` + `Set-Cookie` / 401 / 429 + `Retry-After` |
| GET | `/api/auth/me` | | 200 `{"username"}` / 401 |
| POST | `/api/auth/logout` | | 204, clears the cookie (also without a session) |
| POST | `/api/auth/logout-all` | | 204: ends every session of the user |

Everything except login, logout and `/health` needs the session cookie
(else 401). Every request that changes something, and the WebSocket handshake,
needs an allowed `Origin` (else 403).

Errors: `{"code": "bad_request" | "not_found" | "internal" | "unauthorized" | "forbidden" | "too_many_requests" | "conflict", "message": "..."}`.

The WebSocket carries one envelope:

```jsonc
// client → server
{ "request_id": "uuid", "request": { "op": "ping" } }

// server → client
{ "type": "response", "response": { "request_id": "uuid", "result": { "status": "ok", "data": { "kind": "pong" } } } }
{ "type": "response", "response": { "request_id": "uuid", "result": { "status": "error", "error": { "code": "bad_request", "message": "..." } } } }
```

An unknown or malformed request gets a `bad_request` error with its
`request_id` (empty if the message was not JSON); the socket stays open.

The contract between the mower and the server is wiki [Mower-Protocol](Mower-Protocol): topics, payloads,
commands, chunk transfer. The server implements the state, catalogue, telemetry
and event topics of it (see [Mower ingest](#mower-ingest)), the commands, live
driving and monitor (see [Mower commands](#mower-commands)) and chunk transfer
(see [Firmware over MQTT](#firmware-over-mqtt)); path planning, border recording
and the mower's side of them follow
([blade-of-grass#6](https://github.com/rmx-lt/blade-of-grass/issues/6)).

MQTT topics (`<prefix>` is `mower`; the full table is wiki
[Mower-Protocol](Mower-Protocol) §3):

| Topic | Direction | Payload |
|---|---|---|
| `<prefix>/status/server` | server → all, **retained** | `online` / `offline` (last will) |
| `<prefix>/<name>/cmd` | server → device | a command (JSON), QoS 1 |
| `<prefix>/<name>/cmd/ack` | device → server | the ack of a command |
| `<prefix>/<name>/drive` | server → device | a live-driving setpoint, QoS 0 |
| `<prefix>/<name>/monitor` | device → server | monitor samples, QoS 0 |
| `<prefix>/<name>/fw/…`, `<prefix>/<name>/path/…` | both | chunk transfer: `req` (device → server), `chunk` and `res` (server → device) |
| `<prefix>/<name>/status`, `state`, `telemetry`, `event`, `metrics/…` | device → server | what the mower reports, see [Mower ingest](#mower-ingest) |

The byte layout of a chunk, and the request, are in
[Firmware over MQTT](#firmware-over-mqtt). Only the status, the state and the
catalogue (`metrics/…`) are retained.

The device name travels in the topic (`status` is reserved and cannot be a
device name), not in MQTT 5 properties, so the scheme works on MQTT 3.1.1 and on
small device clients, and a broker ACL can scope each login to its own topics.
The server answers only on the topics of the name it got the request on.

## Firmware over MQTT

The mower downloads a firmware image or a path file as binary chunks on the same
MQTT connection it already uses: **chunk transfer**, wiki
[Mower-Protocol](Mower-Protocol) §12 (the contract; this section says how the
server does it). The mower checks the files itself; the transport
adds the SHA-256 of the whole file to every chunk, so a download can start or
continue at any chunk. Code: `internal/transfer/`.

Two topic sets, each with its own source, so a request on one set can only
reach that set's files:

| Topics (below `<prefix>/<name>/`) | Files | Source |
|---|---|---|
| `fw/req`, `chunk`, `res` | `<version>.bin` | table `firmware_images`, row `version = <version>` |
| `path/req`, `chunk`, `res` | `<path>.json` | table `paths`, row `id = <path>` |

Nothing is read from a folder. A name that is not `<version>.bin` of a stored version
gets `not_found`. The server reads only the asked part of an image from the
database (see [Firmware versions](#firmware-versions)). A path
file is the `doc` of its row (at most 1 MiB) and its hash is the row's `sha256`;
a name that is not `<id>.json` of a stored path gets `not_found`.

A path gets into the table through `transfer.StorePath(ctx, q, id, doc)`, an
internal function (no HTTP route): the tests and, until jobs exist, nothing else
call it. It keeps the bytes as given, so the `size` and `sha256` of a
`path_start` command are the row's.

**One request open per topic set.** The mower has one request open per set, and the
server answers requests on different sets side by side: a path file and a firmware
image download at the same time. A request that arrives while the server still
answers the last one of the same set waits, and a newer one replaces it. The mower can
ask for the next chunk before the broker confirmed the last one to the server. QoS is 1. Chunks and errors are not retained. A topic that does
not parse is ignored.

### Request

The mower publishes a JSON object on `<set>/req`:

```json
{ "request_id": "c0", "file": "1.2.3.bin", "chunk": 0 }
```

| Field | Rule |
|---|---|
| `request_id` | Required. 1–64 of `[A-Za-z0-9_-]`, new for every request. |
| `file` | Required. 1–128 of `[A-Za-z0-9._-]`, never a path (`.` and `..` are refused). |
| `chunk` | Required. An integer from 0. Unknown fields are ignored. |

The body is at most 4096 bytes. There is no `info` request: every chunk carries
the size, the chunk count and the SHA-256.

### Chunk frame

The answer is one binary MQTT payload on `<set>/chunk`: a 64-byte little-endian
header, then the chunk's bytes. Every field is naturally aligned, so a packed C
struct of this layout matches the bytes.

| Offset | Size | Field |
|---|---|---|
| 0 | 4 | Magic `RMFW` (bytes `52 4D 46 57`) |
| 4 | 1 | Header version, `1` |
| 5 | 1 | Flags, `1`: bytes 32–63 are the whole-file SHA-256 |
| 6 | 2 | Header length, `64`. The chunk starts at this offset |
| 8 | 4 | Chunk number |
| 12 | 4 | Number of chunks in the file |
| 16 | 4 | File size, in bytes |
| 20 | 2 | Chunk length: how many bytes follow the header |
| 22 | 2 | Reserved, `0` |
| 24 | 8 | Request-id hash: the first 8 bytes of SHA-256 over the raw UTF-8 `request_id` |
| 32 | 32 | SHA-256 of the whole file, raw bytes (not hex) |
| 64 | chunk length | The chunk |

A chunk is **4096 bytes**, fixed; only the last one of a file is shorter. An
empty file is one chunk of length 0 (with the SHA-256 of empty input). The mower
drops a chunk whose magic, version, flags, header length or reserved field
differ, whose MQTT payload is not `64 + chunk length`, or whose request-id hash
is not that of its open request. A chunk number at or past the chunk count is an
error, not an empty frame.

```c
typedef struct __attribute__((packed)) {
    char magic[4];             /* 'R','M','F','W' */
    uint8_t version;           /* 1 */
    uint8_t flags;             /* 1 */
    uint16_t header_len;       /* 64 */
    uint32_t chunk_index;
    uint32_t chunk_count;
    uint32_t file_size;
    uint16_t chunk_len;
    uint16_t reserved;         /* 0 */
    uint8_t request_id_hash[8];
    uint8_t sha256[32];
} rmx_chunk_header_t;
```

### Errors

An error is JSON on `<set>/res` (never on `chunk`):

```json
{ "request_id": "c3", "error": { "code": "not_found", "message": "no such file" } }
```

| `code` | When |
|---|---|
| `bad_request` | The JSON is not a request, the file name is not allowed, or the chunk number is past the end |
| `not_found` | No such version or path in the table |
| `internal` | The server could not read the file |

`request_id` is empty when the id itself was missing or not valid. Branch on
`code`; the message is for logs.

### The buffer of the mower

**esp-mqtt buffer.** The mower's board is an ESP32. esp-mqtt's receive buffer
(`esp_mqtt_client_config_t.buffer.size`) defaults to
`MQTT_BUFFER_SIZE_BYTE`, which is **1024** unless `CONFIG_MQTT_BUFFER_SIZE`
is set (`mqtt_config.h` in espressif/esp-mqtt). A publish larger than that
buffer is still delivered, as several `MQTT_EVENT_DATA` callbacks with
`current_data_offset` and `total_data_len` (ESP-IDF v5.4.1 MQTT docs). A 4096-byte
chunk plus the 64-byte header and the MQTT framing (topic, packet id) is
about 4.2 KB, so the default 1024-byte buffer works only if the firmware
reassembles those callbacks. Set `buffer.size` to at least 5120 (8192 leaves
room) so one event is the whole frame. `buffer.out_size` can stay at the
default: the mower's request is a small JSON publish.

### Firmware versions

The server keeps images of the autopilot in the table `firmware_images`.
Code: `internal/transfer/firmware.go` (upload, list, delete), `image.go` (what
an image must be), `releases.go` (GitHub) and `update.go` (update from a script).
Images of the gateway board are not here: it is flashed over USB (§6).

| Request | Who | Answer |
|---|---|---|
| `GET /api/firmware` | a logged-in person | `FirmwareList`: version, size, SHA-256, notes, time and who uploaded it, newest first |
| `GET /api/firmware/downloads/{name}` | a logged-in person | `FirmwareDownload`: how far this mower is with a file; 204 if it fetched none. See [the update page](#the-update-page) |
| `POST /api/firmware?notes=…` | a logged-in person | 201 and the version. The body is the file |
| `POST /api/firmware/upload?notes=…` | a script with an upload token | the same |
| `POST /api/firmware/update`, `GET /api/firmware/update/{mower}` | a script with an upload token | see [Update from a script](#update-from-a-script) |
| `DELETE /api/firmware/{version}` | a logged-in person | 204; 409 while a mower runs the version or updates to it |

**What is taken.** The server reads the version from the image, and refuses with `400`
and a clear text:

1. a file of more than 4128768 bytes (`0x3F0000`, the size of `ota_0` and `ota_1`),
2. a file that is not an ESP-IDF image, or is for another chip than the ESP32-P4,
3. an image of another project than `rmx_mower_autopilot`,
4. a version that is not 1 to 31 characters of `[A-Za-z0-9._-]`,
5. a damaged file. The server computes the SHA-256 that ESP-IDF appends to every image.

Images have no signature, because who controls the server can drive the mower anyway
(wiki [Mower-Protocol](Mower-Protocol) §6). Older images have a signature after the
SHA-256. They stay valid, and nothing reads the signature.

A version that is there already gets `409`. Nothing is stored before the whole file
is there and checked, so an upload that breaks off leaves nothing. The server takes
one upload at a time, because the container has 64 MB of memory. A second one gets
`429` with `Retry-After`. An upload can take 5 minutes.

**What stays.** There are two kinds of versions: builds of a developer, whose version starts
with `dev-`, and all others. After each upload, the server keeps the newest 10 of each kind
and deletes the rest. So builds never push a release out.
It never deletes a version that a mower reports in its state, or that an open command `ota` names.

**Releases.** The server looks at the newest release of
[rmx-mower-autopilot](https://github.com/rmx-lt/rmx-mower-autopilot/releases) when it starts
and every 10 minutes. If the version is not in the list, the server downloads it, checks it like
an upload and stores it, with the text of the release as notes and `GitHub` as the uploader.

- The release has the tag `v<version>` and the file `rmx_mower_autopilot-<version>.bin`. The
  image must have the same version.
- The repository is public, so the server needs no token.
- A failure is only a line in the log, and the server tries again after 10 minutes. It does
  not download a file again that is damaged, too large or of another version.
- If you delete the newest release from the list, it comes back.
- Only the released build of the server does this. `bun run dev` and the tests do not use GitHub.

**A token for a script.** Make it on the server. The command prints the token one time, and
the database keeps only its SHA-256. The same command with the same name replaces the
token, and `delete-upload-token` ends it. A token opens only `POST /api/firmware/upload`
and the two routes of `/api/firmware/update`.

```bash
docker compose exec -T app /app/rmx-server create-upload-token autopilot-ci
```

The script sends the `Origin` of the app, like every other client. `curl` waits and tries again after a `429`:

```bash
curl --fail-with-body --retry 5 -X POST \
  -H "Origin: https://app.rmx.lt" \
  -H "Authorization: Bearer $FIRMWARE_UPLOAD_TOKEN" \
  -H "Content-Type: application/octet-stream" \
  --data-binary @build/rmx_mower_autopilot.bin \
  --url-query "notes=What is new" \
  https://app.rmx.lt/api/firmware/upload
```

### Update from a script

The flash tool of the autopilot sends a build from a PC to a mower, with only an upload
token. Every request has the token, and each `POST` also has the `Origin` of the app.

`POST /api/firmware/update` starts the command `ota`, like the button of
[the update page](#the-update-page):

```json
{ "mower": "mower-01", "version": "dev-1a2b3c4-20261223-203000" }
```

| Status | When |
|---|---|
| 200 | The command is sent. The body is the same as for the `GET` |
| 404 | The server does not know the mower or the version |
| 409 | The mower is not connected, is not in the mode `idle` or runs this version already, or an update runs |

`GET /api/firmware/update/{mower}` says how the newest update stands:

```json
{ "online": true, "running": "0.1.0",
  "update": { "version": "dev-1a2b3c4-20261223-203000", "state": "downloading", "percent": 40, "error": null, "message": null } }
```

- `running` is the version in the last state of the mower, or null. `update` is null if
  the mower never had an update.
- `state` is `waiting` (the download did not start), `downloading`, `restarting` (all parts
  are sent), `done` (the new version runs) or `failed`.
- `percent` is 0 to 100, and counts the parts that the server sent.
- `error` is the code of the mower (`rolled_back`, `low_signal`, `download_failed`) or of the
  server (`no_ack`, `server_restarted`, `mower_restarted`). `message` is its text for a person.
- After `no_ack` and `server_restarted`, the server does not know the end. If the mower
  answers later, `state` changes to `done` or to the real error.

### The update page

A person updates a mower on the page "Update a mower". It opens from the side panel of
Home. Code: `web/src/features/update/` and `web/src/layouts/update-window/`.

The page shows the version that the mower runs, its newest update, all versions on the
server, the earlier updates, and a form to upload a file. The button "Update" asks
first, and then sends the command `ota` with the version and the size
([Mower commands](#mower-commands)). The button is off while an update runs, while the
mower is not connected, and in every mode but `idle`. The battery is never a reason.

- **Progress.** The protocol has no message for it. The server remembers the last part of
  a firmware file that it sent to each mower, and the page reads it every 2 s. It is only
  in memory. After a restart of the server, the next part brings it back.
- **After the last part,** the page says that the mower installs the version. The
  final ack ends the update: `done`, or `failed` with a reason, for example `rolled_back`.
- **The person can close the page.** The update goes on, and the page shows it again later.

## Mower ingest

What the mower tells the server, and what the server shows of it. The contract
is wiki [Mower-Protocol](Mower-Protocol) §3, §4, §7 and §16; this section
says what the server does with it. Code: `internal/mower/` (`mqtt.go` payloads,
`catalogue.go`, `store.go`, `service.go`, `http.go`, `ws.go`), wire types in
`internal/api/mower.go`. The command acks and monitor samples, which arrive in the
same queue, are handled by [Mower commands](#mower-commands).

**The server holds no formulas or hardware constants**, except the default
[geometry](#geometry) for older firmware. It stores and shows
what the mower sends. The one other thing it knows about a mower is the list of keys
of §16.4 (`Keys` in `catalogue.go`); everything else (which values exist,
their units, ranges and warning levels) comes from the mower's catalogue.

### What is subscribed and handled

The server subscribes to `<prefix>/+/<topic>` for each topic below, with a clean
session, so retained state and catalogues arrive again after every connect.
Messages of these topics go through one queue and are handled one at a time, in
order (`mqtt.HandleOrdered`); at most 4096 wait, a later one is dropped and
logged. The topics the domain handles:

| Topic | What the server does |
|---|---|
| `status` | `online` / `offline` into `devices.status` |
| `state` | keeps the message as published in `devices.state` |
| `telemetry` | stores every value (below) |
| `event` | stores the event unless it was seen (below) |
| `metrics/<part>` | catalogue (below) |
| `cmd/ack`, `monitor` | see [Mower commands](#mower-commands) |
| `log`, `crash/info`, `crash/chunk`, `crash/res` | see [Logs and crash reports](#logs-and-crash-reports) |

The server does not subscribe to other topics, so the topics that a mower had for
each of its boards before protocol 0.5 do nothing. A device is **learned from its topics**: the
first valid message creates it, and every message sets `last_seen_at`. A
message over 4096 bytes (4160 for `crash/chunk`), one that is not the JSON object the contract
describes, or an unknown status text is dropped and logged; an empty payload
(an emptied retained topic) is ignored.

### State and the boot counter

The state is stored as sent (shown unchanged in the API). The mower's `boot`
(§4.1) is read from its state, telemetry and events. A `boot` higher than the
stored one means the mower restarted: the server records it (`boot_seen_at`)
and pushes a `device_changed` with change `boot`. A lower one is ignored for
this purpose, because the counter only grows and a lower value is a message
held up from before the restart. Every stored value carries its `boot`.
The `speed_limit` field of the state (§7.1: `max`, `transit`,
`edge`, `fill`, `manual`, in m/s) is stored and shown like the rest of it; the
server reads nothing from it. The same holds for `control` (who controls the
mower) and `cert_until`.

While `status` is not `online`, the state is out of date (§7.1). The server still
returns it. `protocol_supported` says whether the server supports the protocol
that the mower reports (§2): version 0.5 or a later minor version of 0. Another
version gets no command except `ota`.

### Catalogues

The mower publishes an `index` (revision and part names) and one message per
part (§16.1). Every message is stored as received (`catalogue_parts`); after
each one the server tries to assemble the catalogue. It **uses a catalogue only
when complete**: the index, and every part it lists, all with the index's
revision. Until then the catalogue in use stays as it was, and the device
shows the waiting revision as `pending_revision` with the `missing_parts`.
Retained parts the index does not list are ignored.

An entry that does not follow §16.2 (a missing required field, a bad name, an
enum without values, a name twice) is left out and logged, so one bad entry
does not hide the rest; a key it would have linked is then not linked. A key
on a family entry (`usage.mqtt.up.*`) is ignored: its members are not known.

### Keys

The keys of §16.4 are resolved over the catalogue in use,
whenever a device is read. Each key gets one state:

| State | When |
|---|---|
| `linked` | exactly one metric names the key (`metric` says which), with the key's type; for `gnss.fix` the metric's `values` are the key's, in order |
| `missing` | no metric names it, or no catalogue is in use yet |
| `duplicate` | more than one metric names it; it counts as not linked and `candidates` lists them |
| `wrong_type` | one metric names it, but with another type than the key |

The app reports the keys that are not `linked`; what depends on them is not shown.

### Telemetry

A telemetry message is stored under its `time` (§4.1), or under the time of
arrival when the mower has no clock (`time: null`) or its time is more than a
day from the server's. Every value becomes one row in `telemetry` by metric
name, whether or not the catalogue lists it: a number as sent, a bool as 1 or
0, an enum as its index. A `null` value (not known) is not stored in the time
series but is the metric's latest value, shown as unknown. Values that are
neither number, bool nor null, and names with control characters, are left out.
`metric_latest` keeps the newest value per metric.

**Counters** (§16.3) are stored as the count since boot, together with `boot`.
The history API returns a counter as a rate: the growth since the previous
point divided by the seconds between them. The first point after a new `boot`
has no rate (the counter started again from 0), and neither has a pair of
points with the same time or a count that went down within one boot.

### Events

An event needs `time`, `boot`, `seq` and `event`; its other fields are kept as
`data`. The server drops an event whose `boot` and `seq` it has already stored
(`device_events` has that as its primary key, so a repeat after a QoS 1 resend
or a restart of the server changes nothing); the same `seq` under another
`boot` is a different event.

### API

All routes need a session; every user sees every device.

| Route | Answer |
|---|---|
| `GET /api/devices` | `DeviceList`: name, first and last seen, `status`, `mode` |
| `GET /api/devices/{name}` | `DeviceDetail`: `status`, `state` (as sent), `boot`, `protocol_supported`, `catalogue` (the revision in use, its parts and metrics, and the pending revision), `keys`, `latest` values; 404 for an unknown device |
| `GET /api/devices/{name}/history?metric=` | `MetricHistory`; optional `from`, `to` (RFC 3339; default the hour before now), `limit` (default 2000, at most 10000; the newest are kept and `truncated` says so), `rate` (default `true` for a counter, `false` otherwise) |
| `GET /api/devices/{name}/events?limit=` | `DeviceEventList`, newest first (default 100, at most 1000) |
| `GET /api/devices/{name}/geometry` | `DeviceGeometry`: `source`, `geometry`, `firmware`, `updated_at`, `edited_by`; 404 before the first answer of the mower |
| `PUT /api/devices/{name}/geometry` | takes a `Geometry` and replaces the default values; 409 when the values come from the mower |
| `GET /api/devices/{name}/logs` | `MowerLog`, oldest first; optional `from`, `to` (RFC 3339), `level` (that level and every more serious one), `limit` (default 500, at most 5000; the newest are kept and `truncated` says so) |
| `GET /api/devices/{name}/crash-reports` | `CrashReportList`, newest first, also the reports that only the mower has (`received_at` is null) |
| `GET /api/devices/{name}/crash-reports/{sha256}` | the bytes of the report, as a download; 404 while the server does not have them |
| `GET /api/devices/{name}/direct-cert?after=` | `DirectCert`: the certificate of the direct link with its private key. See [The certificate of the direct link](#the-certificate-of-the-direct-link) |

A metric name in a family (`usage.mqtt.up.telemetry`) goes in `metric` as it is; the history looks the kind up in the family's entry.

WebSocket requests (envelope as in [Wire protocol](#wire-protocol)):

| `op` | Fields | Answer (`data.kind`) |
|---|---|---|
| `devices` | | `devices`: a `DeviceList` |
| `device` | `name` | `device`: a `DeviceDetail` |
| `metric_history` | `device`, `metric`, optional `from`, `to`, `limit`, `rate` | `metric_history`: a `MetricHistory` |

Pushed to every open socket (no request):

| `type` | Fields | When |
|---|---|---|
| `device_changed` | `device`, `change` | `status`, `state`, `boot`, `catalogue` (the catalogue in use changed, so the keys may have), `event`, `log`, `crash_report` or `geometry`; the client loads what changed again |
| `mower_state` | `device`, `state` | every state message, in order, as the mower sent it |
| `mower_event` | `device`, `event` | every new event, as a `DeviceEvent` |
| `telemetry` | `device`, `time`, `boot`, `values` (`metric`, `value`) | every telemetry message stored, so a live view needs no polling |

### Geometry

The contract is [Mower-Protocol](Mower-Protocol#8-autopilot-commands) §8. Code:
`geometry.go` in `internal/mower/`, wire types in `internal/api/geometry.go`.

When a state arrives, the server sends the command `geometry` in two cases: it has
no geometry of this mower, or the `firmware` in the state is not the one of the
last answer. If the answer is lost, fails or does not follow the contract, the
next state brings the question again. The command is in the list of commands,
without a user.

| Answer | What the server stores |
|---|---|
| `done` | the values, with the source `mower`. Nobody can edit them. They replace edited default values |
| `unknown_cmd` | the default values, with the source `default`, if it has no values yet. A user can edit them. If it has values, they stay: edited ones, and the ones that the mower gave with newer firmware |

The default values are the ones of [Mower-Hardware](Mower-Hardware#geometry). The
server refuses a geometry with fewer than 3 or more than 32 points in the
outline, more than 16 blades, a size of 0 or a number above 5 m.

### Logs and crash reports

The contract is [Mower-Protocol](Mower-Protocol#19-logs-and-crash-reports) §19.
Code: `logs.go`, `crash.go` and `redact.go` in `internal/mower/`, wire types in
`internal/api/logs.go`. Only a logged-in person can read logs and reports.
The command `log_level` sets which lines a mower sends (see
[Mower commands](#mower-commands)).

**Log lines.** The server stores a line once for each mower, `boot` and number.
The time is the one of the mower. If the mower had no clock, the server works
the time out from the uptime, and `time_estimated` is true. `missing_before`
says how many lines directly before a line the server does not have. A log
message does not change the stored `boot`.

The server deletes lines after 14 days, and the oldest lines of a mower above
about 100,000. It does this at its start and every 10 minutes. A mower can send
64 KB at once and then 32 KB per minute, which is double the limit of the
contract. The server drops the messages above that and logs one warning per
minute. The gap stays visible in `missing_before`.

**Crash reports.** After `crash/info` the server asks for one chunk per second
at most, and only while the mower is online in `idle` or `fault`. It asks again
after 10 s without a good answer, up to 5 times. Then it keeps the chunks and
waits for the next `crash/info`. A lost, damaged or late chunk is the same as no
answer, and a repeated one changes nothing.

- The chunks stay in memory until the report is complete and its secrets are
  removed. So the raw bytes are never on the disk of the server. If the server
  restarts in the middle, it starts again at the next `crash/info`, which the
  mower sends when the link comes back.
- The server publishes `crash/done` only after the database committed the
  report. If the database does not take it, the server keeps the bytes and tries
  again every 5 s.
- At most 10 downloads of one mower begin in 24 hours. Each download from
  chunk 0 counts, also a second one of the same report.
- A report over 256 KB is in the list, but the server does not fetch it and
  never sends `crash/done` for it.
- The server keeps the newest 100 reports of each mower, and the newest 20
  entries without the bytes.

**Passwords and keys.** The firmware must not write them into a log line, and it
is the only place that can prevent it for sure. The server removes what it can
recognize before it stores a line or a report:

| What | Log lines | Crash reports |
|---|---|---|
| The caster password, also as `user:password` in base64, and the MQTT password of the server | yes | yes |
| The key of the direct link of this mower, as text and as raw bytes | text | yes |
| A PEM private key, a one-time code, an `Authorization` header, `//user:password@` in an address | yes | yes |
| The value after a word such as `password`, `psk`, `secret`, `token` or `key` and `=` or `:` | yes | yes |
| 14 to 22 digits in a row (IMEI, IMSI, ICCID) | yes | yes |
| A random string of 32 or more characters (hex or base64) | yes | no: a report needs the hash of its firmware |

In a line the server writes `[removed]`. In a report it writes the same number of
`*` and then writes the checksum of the core dump again, so the ESP-IDF tools can
still read the file. `secrets_removed` counts these places. If it is not 0, the
SHA-256 of the file differs from the name of the report.

The server can not find these secrets, so only the firmware can keep them out:

- a password in free text without such a word, for example "the password is abc"
- the raw bytes of a key that only the mower has: the login key, the Wi-Fi
  password, and session keys of TLS
- a value shorter than 6 characters that the server knows

The firmware does this if it never logs such a value, clears a buffer after use,
and keeps `CONFIG_ESP_COREDUMP_CAPTURE_DRAM` off.

## Mower commands

What the server sends the mower: commands, live-driving setpoints, monitor
streams and the correction caster's settings. The contract is wiki
[Mower-Protocol](Mower-Protocol) §5, §6, §8, §9, §13 and §15; this section
says what the server does with it. Code: `internal/mower/` (`command.go`, `drive.go`,
`monitor.go`, `ntrip.go`, the SQL in `store.go`), wire types in
`internal/api/command.go`. The server is the only publisher of commands. Path
planning and border recording logic are not here yet: the server sends
`path_start`, `record_start` and `record_stop` when a user asks, and does nothing
else with them.

### The command sender

A command gets an id (`c-` and 12 hex characters), is written to the `commands`
table in state `sent`, and is published on `<prefix>/<name>/cmd` with
QoS 1. The API answers at once; the outcome follows. `stop` and `manual_stop`
go out first, before the table and before the checks of the mower
([A slow database](#a-slow-database)).

- **Acks.** The mower's ack on `cmd/ack` moves the command: `accepted`
  (a long-running command is running; the resends stop), then `done` or `failed`
  (the final ack; `error`, `message` and `result` are kept). A final ack is final;
  an ack for another device, or for an id the server does not know, is
  ignored.
- **Resend.** No ack within 5 s: the same bytes go out again, with the same id,
  up to 3 times (4 sends in all, `attempts` says how many). Five seconds after the
  last resend the command is `unknown` with the error `no_ack`: the outcome is read
  from the mower's state. An ack that arrives later still settles it.
- **New boot.** When the mower's `boot` value changes, every open command of the
  mower is `failed` with the error `mower_restarted` (§5), except `ota`. The final
  ack of an update arrives after the restart, with the command id kept across it
  (§6), so an update stays `accepted` and is not sent again. If the final ack does
  not arrive within 10 minutes after the last restart, the update is
  `mower_restarted` too. A later final ack still settles it.
- **Older firmware.** A mower answers `unknown_cmd` to a command that its
  firmware does not have (§2). The command is `failed`, and its `message` says
  that the firmware does not know the command and that a newer one can bring it.
  The app shows "The firmware of the mower is too old for this."
- **Server restart.** Commands that were open when the server stopped are
  `unknown` with the error `server_restarted` when it starts.
- **A stop came after it.** A `manual_start`, `blade`, `follow`, `record_start`,
  `path_start` or `resume` that arrived before the last `stop` or `manual_stop` of the
  mower, from any person, does not go out. The answer is a 409. If its entry exists
  already, the command is `failed` with the error `stopped`.
- **Refused before sending.** The device must exist (404). The mower must not be
  offline (its retained status `offline`: 409). A mower that reports a protocol
  this server does not support gets nothing but `ota` (409). The mower itself
  refuses a command that its mode does not allow (`wrong_mode`), or that comes
  while the direct link controls it (`not_in_control`, §17.4).
- **Parameters** are checked against §8 and refused (400) when missing,
  of the wrong type or not defined for the command; a command message is at most
  4096 bytes. `monitor_start` and `monitor_stop` are sent by the monitor, `ntrip_set`
  and `ntrip_clear` by the server itself: asking for them is a 400. `cert` is a
  400 as well: it is a command of the direct link only.

Every change of a command is pushed to the open sockets (`command`).

### API

All routes need a session (and an allowed `Origin` for the POST).

| Route | Answer |
|---|---|
| `POST /api/devices/{name}/commands` | body `CommandRequest`: `cmd`, `params` (an object or null), `expires_in` (seconds, 1 to 3600, or null; the mower refuses the command with `expired` after that). 202 with the `Command` in state `sent`; 400, 404, 409 as above |
| `GET /api/devices/{name}/commands?limit=&cmd=` | `CommandList`, newest first (default 100, at most 1000). With `cmd`, only the commands with this name |
| `GET /api/devices/{name}/commands/{id}` | one `Command` |
| `GET /api/devices/{name}/monitor` | `MonitorStreams`: the streams the server keeps alive for the device |
| `GET /api/ntrip` | `NtripSettings`: whether a caster is set, host, port, mount point and user, and `password_set`; never the password |

Commands a user may send: `stop`, `manual_start`, `manual_stop`, `blade` (`on`,
and `rpm` from 0 to 3000, which `on: true` needs), `follow` (`points` 1 to 100 of
`[lat, lon]`, optional `reverse`, optional `type`: `transit` (the default), `edge` or `fill`),
`speed_limit` (`limits`: one or more of `max`, `transit`, `edge`, `fill`,
`manual`, each a number of 0 or above in m/s, 0 meaning no limit, or `null` for
the firmware's default; any other name or value is a `400`, and the server sets
no upper bound), `record_start` (`session`, optional
`spacing`), `record_stop`, `path_start` (`path`, `size`, `sha256`, optional
`from_point`), `pause`, `resume`, `clear_fault`, `ota` (`version`, optional
`file`, `size`), `restart`, `geometry`, the commands that read the condition of
the mower (§8.1: `status`, `tasks`, `memory`, `network`), and `log_level`
(`level`: `error`, `warning`, `info` or `debug`, optional `seconds` from 1 to
3600, §19.2). The answer of a command is in `result` of the `Command`, as the
mower sent it.

WebSocket requests (`op`):

| `op` | Fields | Answer (`data.kind`) |
|---|---|---|
| `command` | `device`, `cmd`, `params` | `command`: the `Command` in state `sent` |
| `mower_link` | `device` | `mower_link`: `reachable` (the mower is online, and the server has its broker) and `driver` (the id of the command that began the driving, or null) |
| `drive` | `device`, `v`, `w`, `at` | none, unless it fails (an error response) |
| `monitor_watch` | `device`, `metrics`, `rate` | `monitor_watching`: a `MonitorWatching` (`session`, `state`, `budget`, `used`) |
| `monitor_unwatch` | `device`, `session` | `done` |

Pushed to every open socket:

| `type` | Fields | When |
|---|---|---|
| `command` | `command` | a command was created or changed |
| `monitor` | `stream`, `error`, `message` | a monitor stream changed state (`starting`, `running`, `failed`, `stopped`) or the mower's budget changed |
| `monitor_samples` | `device`, `session`, `index`, `time`, `rate`, `metrics`, `samples` | the samples of a stream somebody watches |

A request that gets no response at all (`drive`) is the only exception to "one
response per request": at 10 Hz an answer to each setpoint is noise.

### Live driving

The browser sends `drive` with its setpoint `v` (m/s) and `w` (rad/s) every
100 ms, and with `at`, the time on its own steady clock. The server publishes each
setpoint once, when it arrives, on `drive` with QoS 0 as
`{"seq", "time", "v", "w"}`: `seq` grows by one per setpoint (it is kept per
mower), `time` is the server's clock. The server does not clamp `v` and `w`: it
holds no constants about the hardware, and the mower clamps.

**The server never repeats or keeps a setpoint.** So when they stop, for whatever
reason, the mower stops by itself after 0.4 s (§9):

| What happens | What the server does |
|---|---|
| The tab is closed, the page is frozen | Nothing arrives, so nothing goes out |
| The network of the browser stalls, and the setpoints arrive later in one burst | It drops a setpoint that needed over 0.4 s longer than the fastest one, by `at` |
| The broker is gone | The setpoint is answered with an error, and the driving is over. It does not go on when the broker is back |
| The way to the broker stalls | One setpoint waits there, and behind it only the newest one. The mower drops those of more than 1 s ago by `time`, and those whose age it does not know (§9) |
| The server restarts | It does not know a driver any more, and drops setpoints until the next Start |

`internal/integration/devsim_drive_test.go` measures each case with the
simulated mower. The wheels stand 0.40 to 0.45 s after the last setpoint left the
browser, and the test fails at 0.5 s, the goal of §9.

**One browser drives.** To the mower, every browser is "the server". So the server
lets only one WebSocket drive: the one whose `manual_start` (or `record_start`)
the mower did. The setpoints of others are dropped without an error. A `stop` from
anybody ends the driving at once, before the server asks the database or the
mower. `mower_link` tells every browser the id of the command that began the
driving, so a screen knows if it is its own.

**Commands on the WebSocket.** `command` does the same as the POST. The commands of one
socket reach the mower in their order, except a stop, which goes first. After a newer `stop` or
`manual_stop`, the server does not send an older `manual_start`, `blade`, `follow`, `record_start`, `path_start` or `resume`
again, and after a newer `blade` no older one. Otherwise, a resend could start what
the user stopped.

#### A slow database

The database can stand still for a second. The driving does not wait for it:

- The reader of a socket never waits for a request. Each setpoint goes past the
  requests that wait. The others keep their order, and 64 of them can wait. One more
  closes the socket with "try again later", and then the mower stops by itself.
- `stop` and `manual_stop` go out at once. When one arrives, the setpoints end, and then
  it goes to the broker. The server looks for the mower in the database after that. This
  decides only the answer (404 and 409 as for the other commands) and the entry. The ack can come before the entry, and
  then the server adds it as soon as the entry exists. If the database does not answer
  in 10 s, the answer is an error, and the log says "a stop was sent, but it cannot be stored".
- Each request has a number from its arrival. So the server knows which start
  commands came before a stop, whatever they wait for. The last look is directly before
  the publish. Setpoints, start commands and stops of one mower go to the broker one
  after another, so none of the first two follows a stop. A stop waits at most 0.3 s for
  a command before it whose receipt the broker does not send.
- A stop over HTTP still waits for the check of the session, which needs a free connection to
  the database (`DB_MAX_CONNECTIONS`). The app stops over its open socket, which has no such check.
- A logout ends the setpoints and the waiting requests of the session at once. The deletion of the
  session waits. "Log out everywhere" must read the session first, to know the user. A command
  that the server handles at that moment, and a stop, still go out.
- When the mower did the `manual_start` of another person, the setpoints of the first person
  end with the arrival of the ack. The ack does not wait for the messages before it.

`internal/integration/slow_database_test.go` locks the tables: a stop is on the broker in
less than 0.1 s, and no setpoint comes later than 0.1 s after a logout or a change of driver.

### Monitor streams

`monitor_watch` asks for a fast stream of metrics of the mower (§15). The
server checks the metrics and the rate against the catalogue in use (a
metric that does not exist, or a rate it does not offer: 400), picks a session id
(`m-…`), sends `monitor_start` with `hold` 15 and answers at once with the stream
in state `starting`; the mower's ack turns it `running` (or `failed`, with the
mower's error, for example `over_budget`) and arrives as a `monitor` push.

- **Only while watched.** The client sends `monitor_watch` again every 5 to 10 s
  while the chart is open; the same metrics and rate share one stream. While
  the last watch request is less than 15 s old, the server sends `monitor_start`
  again every 5 s with the same session and a new command id, which extends the
  stream. After that it sends `monitor_stop` and forgets the stream. A stream
  also ends with `monitor_unwatch`, which stops it for every client of it.
- **Samples** from `monitor` are relayed as `monitor_samples` while the
  stream is watched, and dropped otherwise. They are not stored.
- **Budget.** Every `monitor_start` ack reports `budget` and `used`, on success and
  on failure; the server keeps the last values per mower and shows them in
  `MonitorWatching`, so the app can show what is left. The server does not compute
  the budget itself.
- The monitor commands are not stored in `commands`: they come every few seconds.
  They are resent, and fail with `no_ack`, like any command.

### Corrections (`ntrip_set`)

The NTRIP client runs on the mower and keeps its settings across restarts, so
the server sends them once per mower and again when they change (§13). The
settings are the server's environment: `NTRIP_HOST`, `NTRIP_PORT` (default 2101),
`NTRIP_MOUNTPOINT`, `NTRIP_USER` and `NTRIP_PASSWORD`, all four or none. The
password is a secret like `MQTT_PASSWORD`: it is read only from the environment,
goes to the mower in `ntrip_set` and nowhere else. It is not written to the
database (the stored command has no `password`), not logged, not returned by the
API and not pushed; `config.NTRIP` prints without it.

The server decides when to send from the mower's retained state, which arrives
whenever the mower's link to the server comes up. It sends `ntrip_set` when it
has no fingerprint of acknowledged settings for the mower, or when the stored one
differs from the current settings (any field, the password included). At most
once per 30 s per mower. After a try that did not succeed (`failed`, no answer,
or skipped because of the 30 s), the server tries again by itself 30 s after the
last try, for as long as the mower is online and its settings are different. An
offline mower gets the settings when it comes back. The state does not say whether the mower still has the
settings, so the server does not see it when a mower loses them. In that case,
delete the row of the mower in `ntrip_sent`.
The fingerprint (table `ntrip_sent`) is stored when the mower acks `done`; it is
an HMAC-SHA-256 keyed with `MQTT_PASSWORD`, so it does not reveal the password.
Settings removed from the environment send `ntrip_clear` to a mower that has
them. A change of the settings is a change of the environment, so it takes
effect when the server starts again.

## Login and sessions

How the app logs people in. Code: `internal/auth/` and
`web/src/features/auth/`.

```
browser                                   rmx-server                       TimescaleDB
  │ POST /api/auth/login {user,pw}           │                                 │
  │ ───────────────────────────────────────▶ │ Argon2id check (slow, 19 MiB)   │
  │                                          │ token = 32 random bytes         │
  │                                          │ INSERT sessions(sha256(token))  │──▶
  │ ◀── Set-Cookie: __Host-app_session=<token>; HttpOnly; Secure; SameSite=Strict; Path=/
  │                                          │                                 │
  │ GET /api/auth/me  (the browser adds the cookie)                            │
  │ GET /ws + Upgrade (the cookie too)       │ look up sha256(cookie):         │
  │ ───────────────────────────────────────▶ │ exists, not idle, not expired?  │──▶
  │ ◀── 200 / 101 Switching Protocols, or 401                                  │
  │ POST /api/auth/logout                    │ DELETE the row                  │──▶
```

**Why a session cookie, and not basic auth or a token in JavaScript**

- *Basic auth* (what Caddy did before): the browser sends the password itself
  with every request, there is no real logout, and iOS WebKit doesn't send it
  on WebSocket handshakes (the WSS of the first, Caddy-protected version failed on iPhones). Browsers do
  send cookies on WebSocket handshakes, so checking the cookie there fixes it.
- *A token kept by JavaScript* (localStorage, `Authorization: Bearer`, often a
  JWT): any script that runs on the page (an XSS bug, a compromised npm
  package) can read it and use it elsewhere. An `HttpOnly` cookie can't be
  read by scripts at all. Browsers also can't set headers on WebSocket
  handshakes, so such tokens end up in URLs, which get logged.
- *A row in the database* can be revoked at once: logout, "log out
  everywhere", a password change. A signed stateless token (JWT) stays valid
  until it expires.

**The choices, one by one**

| What | Choice | Why |
|---|---|---|
| Password hash | Argon2id (m = 19 MiB, t = 2, p = 1), random salt | OWASP's recommendation. Slow and memory-hard, so stolen hashes are expensive to crack. The PHC string stores its parameters, so they can be raised later. One check at a time, because the app container has a 64 MB memory limit. |
| Password rules | 12–256 characters, nothing else | NIST SP 800-63B: length matters, composition rules don't. |
| Session id | 32 bytes from the OS random generator (64 hex characters) | 256 bits can't be guessed. |
| Stored as | SHA-256 of the token | A leaked database dump has no working sessions. A fast hash is fine because the token is random (passwords need the slow one). |
| Timeouts | idle 7 days (sliding), absolute 30 days | Stay logged in on your own phone, but nothing lives forever. `last_seen_at` is written at most once a minute. Timed-out rows are deleted every hour. |
| Logout | deletes the row, clears the cookie | The cookie is worthless afterwards, even if someone copied it. "Log out everywhere" and `set-password` delete all rows of the user. The server closes the open WebSockets of the session (code 4001) at once at a logout, at "Log out everywhere" and at a new login with the old cookie, before it asks the database to delete the row. An expired session and `set-password` end them within 30 s: an open WebSocket re-checks its session with every ping. |
| New session id at every login | yes | Prevents session fixation. |
| `HttpOnly` | yes | Scripts can't read the cookie. |
| `Secure` | yes | HTTPS only. (Browsers treat `http://localhost` as secure, so local development works.) |
| `SameSite` | **Strict** | The cookie is never sent on requests that another site starts, so a foreign page can't use it (CSRF). Lax would also send it when someone follows a link here from another site; we don't need that, because the page (static files) is public and only its own same-site API calls need the cookie. |
| `Path` | `/` | The app has its own host, `app.rmx.lt`, so the whole host is the app. The `__Host-` prefix requires `Path=/`. |
| Prefix | `__Host-` (`__Host-app_session`) | Browsers accept such a cookie only with `Secure`, from an HTTPS page, with `Path=/` and without `Domain=`. So plain HTTP can't set or overwrite it, and another host under `rmx.lt` can't plant a cookie with the same name that would be sent here. If a request still carries our cookie name twice, the server treats it as logged out rather than guess which one is real. |
| CSRF | SameSite **plus** an `Origin` check | SameSite works per *site* (all of `rmx.lt`), and not every browser enforces it. Every request that isn't GET/HEAD/OPTIONS, and every WebSocket handshake, must have an `Origin` from `ALLOWED_ORIGINS`, or it gets 403. The login too (no "log the victim into the attacker's account"). WebSockets matter most: CORS doesn't cover them, so without this any website could open one with the user's cookie ("cross-site WebSocket hijacking"). |
| Password guessing | in-memory backoff per username and per IP | 5 free failures per username (20 per IP), then 1 s, 2 s, 4 s … up to 15 min; while waiting, even the right password gets 429. Unknown usernames are checked against a dummy hash, so they take as long and get the same answer. A restart forgets the counters; several instances would need a shared store. |
| Client IP | last `X-Forwarded-For` entry, else the TCP peer | Caddy sets that header; the app's port is not published, so only Caddy reaches it. |
| Caching | `Cache-Control: no-store` behind the login | No copy of user data in a shared cache, or in the back button after logout. |

**What's public:** `/health` (only up/down and the version, for the
deploy script and monitoring), login and logout, the two requests of a mower
without certificates ([Certificates by one-time code](#certificates-by-one-time-code)),
the firmware upload of a script, which needs an upload token ([Firmware versions](#firmware-versions)),
and the web app's static files (the same code as in this repository, no data). The router (`internal/httpx`)
has only two ways to add a route, `Public()` and `Protected()`, and every
`Protected()` route needs a session. A unit test (`internal/app/routes_test.go`)
compares the public routes with an allow-list, so a new public route fails CI
until someone deliberately adds it there.

**MQTT is for devices only.** Browsers don't talk to Mosquitto: they go
through the server's WebSocket with their session, so there is one login for
people and one place that checks it. Devices have their own broker logins
(one per device on the VPS), limited by the broker's ACL to their own
topics.

### Users

There is no sign-up page. Users are managed with subcommands of the server
binary, which need only `DATABASE_URL` and run the migrations first. The
password is read from **stdin** (on a terminal: asked twice, not shown), never
from the command line, which would end up in the shell history and the
process list.

```powershell
# Local development (DATABASE_URL comes from .env):
go run ./cmd/rmx-server create-user alice      # asks for the password
go run ./cmd/rmx-server set-password alice     # new password, ends all sessions
go run ./cmd/rmx-server delete-user alice      # also deletes the sessions
```

On the VPS, inside the running container (distroless: no shell, so the
password is piped in from the host):

```bash
docker compose exec -T app /app/rmx-server create-user admin < password-file
```

Usernames: 1–32 characters `a-z 0-9 . _ -`, case-insensitive. Passwords:
12–256 characters. There is no default user and no default password.

## Certificates by one-time code

A mower without valid certificates asks the server for a one-time code. A person
who is logged in approves the code and chooses the name of the mower. The mower
then collects its two certificates. The side of the mower is a contract:
[Mower-Protocol](Mower-Protocol) §18. The files that the server and the broker
share are a contract too: [Server-Infra](Server-Infra), "Device certificates:
signing key and revocation list". This section has the rest.

Code: `internal/deviceca/` (key, signature, revocation list) and
`internal/mower/enroll.go` (codes, approval, revocation).

### The CA of the server

The server is its own CA ([Device-CA](Device-CA)). Nobody signs anything by hand. If
`DEVICE_CA_DIR` is set, each start makes what is missing in this folder:

1. `issuing.key.pem`: the signing key. The server never replaces a key file that
   exists. If it cannot read the key, it writes an error to its log and starts without
   signing. Everything else works.
2. `issuing.pem`: the signing certificate, self-signed. The server keeps it while it is usable.
   If the certificate ended, is damaged or does not fit the key, the server makes a
   new one and writes the reason to its log.
3. `crl.pem`: the revocation list, also an empty one. No code can be approved before the list is there.
   The server writes the list last, and again after each new certificate, because the host
   copies both files to the broker when the list changes.

| Part of `issuing.pem` | Value |
|---|---|
| Subject | `CN=RMX Server Issuing CA` |
| Key, signature | ECDSA P-256, SHA-256, signed by its own key |
| Extensions | `basicConstraints` `CA:TRUE, pathlen:0`; `keyUsage` with `keyCertSign` and `cRLSign`; a `subjectKeyIdentifier` from the key |
| Dates | valid for 20 years |

The subject and the `subjectKeyIdentifier` depend only on the key. So the login
certificates of the mowers and the revocation list stay valid with a new signing
certificate. If the key is lost, the server makes a new key, and the broker then refuses
every login certificate from the old key.

### The page for the code

The page of the mower links to `/approve#<code>`. The page is also in the side panel of
Home ("Connect a mower"). Code: `web/src/features/approve/` and
`web/src/layouts/approve-window/`.

1. The person types the code. A link fills it in. The app then removes the code
   from the address, so it is not in the history of the browser. It keeps the code
   during a login.
2. The person chooses the name of the mower. The page marks a name that is in use.
3. The page shows the code again, and what will happen. The person must confirm that
   the page of the mower shows this code. Only then the button works.
4. The page shows the result. It asks the server every 3 s until the mower is
   connected or the code ended.

A link never approves a code by itself. The page has two warnings:

- Somebody sent the code or the link: stop, because a stranger can also ask for a code.
- The name is in use: a mower that works with this name can lose its connection.
  The button is then red and says "Replace the access".

The page does not use the word certificate. It says "access". When the server refuses
a name, the page also shows the text of the server, for the person who runs it.
If another person used the code before, the page says so and shows the name.

### The requests of the app

All of them need a session. A code is always in the body and never in the
address, because the proxy logs addresses.

| Request | Body | Answer |
|---|---|---|
| `POST /api/mower-codes/lookup` | `MowerCodeLookup`: `code` | `MowerCodeStatus` |
| `POST /api/mower-codes/approve` | `MowerCodeApproval`: `code`, `name` | `MowerCodeStatus` |

`MowerCodeStatus` has:

- `state`: `waiting`, `approved`, `collected` (the mower has its certificates) or
  `in_use` (the mower logged in with them).
- `until`: when the code ends.
- `name` and `cert_until`: null while the state is `waiting`.
- `names`: the names that the server can approve. If `cert_until` of a name is not
  null, the name has a login certificate, and an approval replaces it.

| Status | When |
|---|---|
| 400 | The text is not a code, or the name is not allowed |
| 404 | The code is wrong or ended |
| 409 | The code was already approved, or one of the two certificates is not possible. `message` says what is missing. In the second case the code stays valid |
| 429 | Too many wrong codes. `Retry-After` has the seconds |

**A name needs a link certificate first.** The server does not make the
certificate of `<name>.direct.rmx.lt`. It reads it from `DIRECT_CERT_DIR`. For a
new name, add the name to `direct_mowers` in `rmx-server-infra` and deploy it. The
answer 409 says so.

### What is stored

- Codes are in `mower_codes`, one row for each key of a mower. A new request of
  the same key replaces the row, so the older code ends. A restart of the server loses no code.
- The device code is stored only as SHA-256. The private key of the link
  certificate is not in the database. The server reads it from its file for each collect request.
- `mower_certs` keeps each login certificate with its serial, its dates and the
  person who approved it.
- A login certificate is valid for 3650 days, but ends at least one day before the
  signing certificate.
- No code and no key is in a log. A test reads the whole log of a run for them.

### Limits

All limits are in memory. IPv6 addresses count per /64.

| What | Limit |
|---|---|
| Ask for a code | 20 at once per address, then one each 10 s |
| Collect | 60 at once per address, then 5 each second |
| Open codes of all mowers | 10,000 |
| Wrong codes | 10 free per person and 30 per address, then a wait of 1 s that doubles up to 15 min |

> ⚠️ Approve only a code that you read on the page of the mower. Everybody on the
> internet can ask for a code and send you the link. If you approve it, that person
> gets the certificates of the mower.

The first two are budgets that refill, because many mowers can share one address
of the mobile network. There are 20^8 codes, so a guess has no real chance.

### When the old certificate is revoked

A new certificate for a name does not end the old one at once. The server first
waits for a login with the new one. The broker does not say which certificate a
login used, so the server takes these two messages as the sign, in this order:

1. After the mower collected its certificates, a live `online` arrives. The
   `online` that the broker stored from before does not count.
2. A `state` arrives, and its `cert_until` is the end of the link certificate that
   the mower collected together with the login certificate.

The mower stores both certificates together, so the second message shows that it
has the new ones. Then the server revokes all older certificates of the name.

This sign has one limit. If a second board gets the name of a mower that still works,
and the link certificate did not change in between, both boards report the same
`cert_until`. The next login of the first board then revokes its own certificate,
even before the second board logged in. `names` in the look-up shows a name that is in use.

The server writes `crl.pem` after each revocation. It also looks at the list at the
start and every 10 minutes, and writes a new one when fewer than 60 days are left.
A new list keeps all entries of the last one until they expire, so a lost database
does not bring a revoked certificate back.

The server knows only the certificates that it signed. It cannot revoke a
certificate from the CA on the PC.

## Planning API

Where the web app keeps what users plan: their maps and their settings, per
user. Code: `internal/planning/`, wire types in `internal/api/planning.go`
(generated to `web/src/data/api/generated/`). All routes need a session;
another user's map answers 404, as if it did not exist.

**Names.** A **map** is one garden or site, drawn on the canvas. It has
**zones**: named parts of the map, such as "Front lawn", that own their drawn
shapes and, later, their settings (cut height and others). A zone's polygons
are its **areas**, each with a category:

| Category | Meaning |
|---|---|
| `mowing` | mow it |
| `no_go` | never enter: trees, beds, ponds, anything fixed the mower must avoid |
| `navigation` | drive through without mowing: paths between lawns, the way to the dock |

These follow other robot mower apps (Husqvarna: work area, stay-out zone,
transport path; Mammotion: task area, no-go zone, channel; OpenMowerNext:
operation, exclusion and navigation areas). In those apps a drawn no-go area
is how a fixed obstacle is mapped; "obstacle" means what the mower's sensors
find while driving.

| Route | Body → answer |
|---|---|
| `GET /api/maps` | → `MapList`: id, name, revision, area counts per category (over all zones), `updated_at`; newest change first |
| `POST /api/maps` | `MapCreate` {name, doc} → 201 `MapDetail` at revision 1 |
| `GET /api/maps/{id}` | → `MapDetail` {id, name, revision, updated_at, doc} |
| `PUT /api/maps/{id}` | `MapUpdate` {name, revision, doc} → `MapDetail` at revision + 1; 409 `conflict` when `revision` is not the stored one |
| `DELETE /api/maps/{id}` | → 204 |
| `GET /api/settings` | → `SettingList` {settings: [{key, value}]}, sorted by key |
| `PUT /api/settings/{key}` | `SettingValue` {value: any JSON but null} → 204 |
| `DELETE /api/settings/{key}` | → 204, also when the key was not set |

The type is `MapDetail`, not `Map`, so the generated TypeScript doesn't
shadow JavaScript's `Map`.

**One document per map.** The client loads and saves a map as a whole, so
its content is one JSON document (`MapDoc`): `zones` and `geo_anchor`
(WGS-84 of the canvas origin, or null). A zone is `{ id, name, areas }`; an
area is `{ id, category, vertices }`. A missing list comes back as an empty
array. The server refuses a document (400) without a zone, with a zone name
that is empty or longer than 100 characters after removing surrounding spaces,
with two zones of one id, with two areas of one id (area ids are unique in the
whole map, not per zone), with an area category other than the three above,
and over the limits below. Members a document stored by an earlier version
still has (format, type, coordinate system, headland, area `type`, `points`,
`layer_settings`) are ignored on read and dropped by the next save.

**Maps from before zones.** The first version of the document had `zones` as
the polygons themselves. Development data, so there is no conversion: the
migration `20261118000000_map_zones.sql` deletes every map whose first zone has
no `areas`. A map in the old format that still gets in (a restored backup) is
listed with zero counts, and the web app refuses to open it with a message on
Home; it can be deleted from its menu.

**Revisions instead of last-write-wins.** Every save names the revision it
started from. If another browser saved in between, the save is refused with
409. The web app then saves over the stored revision (see
[Web app](#web-app), "Saving"); another client may instead reload.

**Limits** (400 when exceeded): a name of 1 to 100 characters (surrounding
spaces removed), a body of at most 4 MiB, 5000 areas, 100 000 vertices,
a geo anchor inside
±90/±180. Setting keys match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`, values are
at most 16 KiB of JSON, at most 100 settings per user.

## Web app

The web app in `web/` is the blade-terminal workbench, ported from
[jRmx0/blade-terminal](https://github.com/jRmx0/blade-terminal) at commit
`65d23b7` (rmx-server-app#51): draw a map (mowing areas and no-go areas) on a canvas, inspect it, and save it. It opens on the login form
when there is no session; after login the shell loads (see "The shell" below).
While logged in the
app keeps the WebSocket open; when it closes, the app asks `/api/auth/me`
whether the session still exists and shows the login form if not.

- **Data lives on the server.** Each user's maps and settings are stored by the
  [Planning API](#planning-api), so they follow the user to any browser. Code:
  `web/src/data/planning/` (the API client is `web/src/data/api/planning.ts`).
  The browser keeps no planning data; the IndexedDB database `blade-terminal`
  of earlier versions is deleted at login, without import. The UI and the code
  use the server's names: map, zone, area, mowing area, no-go area, and the
  area categories `mowing` and `no_go` as they are, with no translation
  ([rmx-server-app#82](https://github.com/rmx-lt/rmx-server-app/issues/82)).
  The web app can't draw navigation areas yet
  ([rmx-server-app#81](https://github.com/rmx-lt/rmx-server-app/issues/81)), so
  `src/data/planning/maps.ts` keeps a map's navigation areas, and the areas of
  zones it does not show, out of the canvas and writes them back unchanged on
  every save (renumbered if a drawn area took their id). The open map's zones
  and the active zone (the zone the canvas shows and drawing adds to; for now
  the first, and a map has one) are in `model/mapStore.ts`; the canvas holds the
  active zone's areas. A new map is created with one zone, "Zone 1".
- **Saving.** Everything is saved by itself; there is no save status, Save
  button, autosave switch or leave-page warning. A new map (New map on
  Home, Ctrl+Alt+N) is created on the server at once. After login the app
  opens the map opened last in this browser (its id is kept in `localStorage`,
  key `rmx:last-map`), or shows Home when there is none, it no longer exists or
  the server can't open it (the message is on Home, and the key is forgotten).
  When the network goes away during this load, for example for the mower's
  Wi-Fi, the page and the key stay;
  nothing is created by itself. Duplicate in a map's menu on Home makes a copy
  ("name (copy)") and makes it the open map, and Home stays. A change is saved
  one second after the last one (a burst is one save): the whole map with the
  `revision` it was loaded or saved at (`web/src/data/planning/autosave.ts`,
  wired up in `features/canvas-editing/data/canvasBridge.ts`). A failed save is
  retried after 1 s, then 2, 4, 8 and at most every 15 s, and at once when the
  WebSocket opens again, so changes made while the server is down are sent when
  it is back. Before another map is opened or made, a waiting save is run first;
  if it fails the switch is refused. When the map was saved elsewhere in
  between (409 `conflict`), the client reads the stored revision and saves its
  own document over it: the user's change is never dropped, the other window's
  change to the same map is. The only state shown is the connection: "Server: live"
  while the WebSocket is open, "Server: offline" otherwise (bottom bar).
- **Settings.** UI preferences (unit of measure, floating panels) and the
  default geo anchor of new maps (`geoAnchor.default`) are per-user settings,
  read once per login.
- **Layers.** Users can't change styles. The widths of the area layers are
  constants (`LAYER_STYLE` in
  `web/src/config/canvas-editing/canvasConfig.ts`), the colours come from the
  theme (see "Name, logo and theme"), and the code decides what is
  visible: the map background when the map has a geo anchor, and the grid on the
  Grid map type (or when the map has no anchor, so the canvas is never bare).
  The background has three types: Satellite (ArcGIS World Imagery), Map (ArcGIS
  World Street Map), both from `server.arcgisonline.com`, no key, attribution
  shown in a strip over the full width of the canvas bottom, with the canvas controls above it (also on Grid; the controls sit 24px from the bottom and the side edges of the canvas, just above the strip) (the OpenStreetMap tile servers are not used: their usage
  policy rules out bulk loading), and Grid (no tiles, no request, only the
  grid). The Layers button in the bottom left corner of the canvas is captioned "Layers" and, while its card (below) is open, shows the name of the type
  it switches to, changing back as the card closes; it does not move on hover or press (a click toggles Satellite and Grid; from Map it goes to
  Satellite). Hovering or focusing it opens a separate card of tiles to its right (the three
  types and More; names under the pictures, the current type marked; the card is as high as the button; the Satellite and Map pictures are one bundled sample tile each, in `web/src/assets`); the card stays open for 2 seconds after the cursor leaves. More
  opens a "Map details" panel that takes the place of the button and the card, with a "Map type" section; it
  closes only with its X or Escape and then the button returns. Map details marks the current type too. The choice is the per-user setting `map.layer`
  (`satellite`, `street` or `empty`; any other value reads as satellite). Tiles load smoothly:
  a tile that has not arrived yet is drawn from the cached tiles of the zoom
  levels around it (scaled), the image cache holds at most 600 tiles, and loads
  nobody needs any more (a fast zoom or pan) are cancelled. A new map gets the
  user's default anchor (none when unset: no background). The anchor of the open
  map is set in the Settings modal, Map defaults: "Use my location" (the
  message names the real reason when the browser refuses: permission blocked,
  position unavailable, timeout, or a page that is not https), "Use my default"
  or typed coordinates. Moving
  the anchor keeps the zones at their canvas coordinates: they move with it over
  the earth.
  The grid has two levels (a stronger line every 5 minor cells; the cell size
  follows the zoom through `pickGridLevel`, from 0.04 to 40 000 map
  units) and fades out towards the edges. The zoom goes up to 200 (a 20 cm
  line is 40 px wide when the map unit is metres); the wheel (Alt + wheel),
  the buttons and the shortcuts animate to their target, anchored on the cursor
  (the canvas centre for buttons and shortcuts), and a new step retargets it.
  Fit and Home animate the same way (position and scale), and a wheel step or a
  new action retargets them. Pan and zoom never run together: a pan drag
  (`panning` in `canvasViewStore`) stops a running animation, and wheel, buttons,
  shortcuts, Fit and Home do nothing until it ends. In select mode an area brightens its fill on hover
  and more when selected; the vertices of the selected area are small squares
  filled in the area colour (a thin ring in that colour on hover, a thicker one when selected),
  and an edge midpoint is a plain ring that shows only when the cursor is near.
  Handle sizes are screen pixels, constant at every zoom, and follow SolidCraft's sketch editor:
  a 5 px square, a radius-6 vertex ring, a radius-4 midpoint ring. A press within 8 px grabs a
  vertex or a midpoint (the midpoint ring shows from 14 px), and a vertex pulled from a midpoint
  keeps its offset from the cursor instead of jumping to it.
  The bottom bar of the workbench shows a scale bar as long as one grid cell,
  labelled in the map's unit, on every map type.
  The map has no format, type, coordinate system, headland, route points or
  zone type, and there is no map generator, vertex modifier or XML import and
  export. The mower owns its dimensions, so the headland comes back when it
  reports them
  ([rmx-server-app#100](https://github.com/rmx-lt/rmx-server-app/issues/100));
  `web/src/features/canvas-editing/utils/headlandGeometry.ts` is kept for that,
  unused for now.
- **Name, logo and theme.** The client is called **RMX** (page title, header,
  login form); the repository, Go module and wiki keep their names. The logo is
  the RMX mark (`web/src/assets/rmx-logo.png`, shown with rounded corners like
  the organization avatar; `rmx-favicon.png` is the rounded favicon). Colours
  are named tokens defined once in `web/src/styles/index.css` with Tailwind's
  `@theme` (utilities `bg-surface`, `text-fg`, `border-line`, `bg-accent` and so
  on; the light set is the `@theme` block, the dark set overrides it under
  `data-theme="dark"`). Components use the token names, never fixed greys or
  hex values. Tokens: `page` (app background, canvas), `surface` (panels, bars,
  menus, modals), `raised`, `hover`, `pressed`, `line`, `line-strong`, `fg`,
  `muted`, `faint` (placeholders and disabled only; below 4.5:1), `accent`,
  `accent-hover`, `on-accent`, `danger`, `danger-soft`, `ok`, `warn`, `overlay`,
  and `canvas-*` (grid, mowing and no-go stroke and fill, handles). Konva needs
  concrete colours, so the canvas layers read the `canvas-*` variables through
  `useCanvasColors` (`web/src/hooks/useTheme.ts`) and redraw when the theme
  changes, with no reload. The default follows the system
  (`prefers-color-scheme`); the user's choice (system, dark, light) is kept in
  the browser (`localStorage` key `rmx:theme`, no server involved), and a small
  script in `public/index.html` applies it before first paint, so there is no
  flash. The choice is made in the settings modal, page
  Appearance.
- **The shell.** The structure of the Claude desktop app, with the canvas in
  place of the chat. The app shows one of two pages, held by one store value
  (`model/pageStore.ts`, `home` or `workbench`; there is no router), each with
  a side panel on the left and the bottom bar under everything:
  - **Bottom bar** (`layouts/bottom-bar/`): a thin bar across the full width,
    on both pages. It holds the server status, "Server: live" or "Server:
    offline" (tooltip: "Connected to the server" / "No connection to the server"), and nothing else. There is no "reconnecting": the socket's retry
    cycle would only make it flicker.
  - **Home** (`layouts/home-window/`, modelled on SolidCraft's start page).
    Side panel: logo and name, "Back to *map name*" with its key hint (Esc;
    only when a map is open), New map (Ctrl+Alt+N), and at the bottom the
    account menu and the settings button. Work area: a New map card (map icon with
    a plus, accent border) and the
    list of maps, newest change first, with the time of the last change; the
    open map is highlighted, and stronger when hovered. A click opens a map in the
    workbench; its menu has Rename (in place), Duplicate and Delete (a
    confirmation first). Deleting the open map leaves no map open and the user
    on Home. The actions are those in `features/map-manager/data/mapBridge.ts`,
    the same code as before the move.
  - **Workbench** (`layouts/workbench-window/`):
    - **Side panel** (left, collapsible; Ctrl+Alt+C): no logo or name; it
      starts with the close button at the left, in the place of the top bar's
      open button, so the toggle does not move. A Home button, the mode switch, then the **Zones** list of the open map (in
      every mode): the active zone is marked, a zone is renamed from its menu
      (Rename) or by double click, in place, and the change is saved by the
      autosave. There is no add, delete or reorder of zones yet. Then a device spot (placeholder until
      [rmx-server-app#93](https://github.com/rmx-lt/rmx-server-app/issues/93)),
      and at the bottom the account menu and the settings button. It has no map
      list and no New map. **Both panels are resizable** (from 768 px, from
      1024 px for the right one): drag the inner edge between 224 and 480 px; the
      width is kept in `localStorage` (`rmx:panel-widths`). At the minimum width,
      dragging on past half of it closes the panel, and in the same drag,
      coming back past that point opens it again. The strip is a 2 px accent line on
      the panel edge, shown on hover and during the whole drag (the cursor stays
      the resize cursor until release, also after the panel closed). Opening,
      closing or resizing a panel only changes the size of the canvas view; the
      canvas keeps what is on screen where it is (the view is shifted back when
      the left edge moves, in the same frame: `useCanvasSize` commits React and
      draws the stage synchronously in its `ResizeObserver` callback). The toggle buttons use one icon per panel
      (`PanelLeft`, `PanelRight`) whether it is open or closed.
    - **Top bar:** over the canvas and the right panel, up to the right edge,
      with a line under it. The open map's name is at the left (click to
      rename); its edit box is as wide as the name, between one letter and a
      maximum width (a hidden copy of the text sets it, because CSS
      `field-sizing` is missing in Firefox), and a long name is cut with an
      ellipsis when not edited. The right panel toggle is at the right.
    - **Canvas** in the middle, with the tool strip floating at the bottom
      middle (a rounded strip) and the view controls (zoom in, zoom out, fit
      all areas, home) at the bottom right in every mode.
    - **Right panel** (collapsible; Ctrl+Alt+I) with the tabs Details (under
      the active zone's name: its area counts, area to mow and perimeter; for a
      selected area its category and gross and net area; no vertex data) and Monitor (a
      placeholder).
  - **Modals** (`components/ui/Modal.tsx`) fade the backdrop and scale and fade
    the panel in step (150 ms), on open and on close.
  - **Settings modal**: a page list on the left, on both pages. Account (user
    name, log out, log out everywhere), Appearance (theme, unit of measure) and
    Map defaults (the default geo anchor of new maps, and the open map's own).
    Later pages (users, NTRIP, devices, shortcuts) come with their own issues.
  - **Tooltips** (`components/tooltip/Tooltip.tsx`, no dependency): one
    component for every control that needs one, a small dark box with the label
    and, where there is one, the shortcut in a muted tone. It shows after a
    short hover and at once on keyboard focus, hides on Escape and on press,
    stays inside the window, and is linked to its control with
    `aria-describedby`. Shortcuts come from
    `config/shortcut-manager/workbenchShortcutsConfig.ts`, not typed again. No
    native `title` attributes are used. UI text is not selectable (`select-none` on
    `body` in `index.css`); inputs, text areas and `role="alert"` messages opt back
    in. The text selection colour is the browser's.
  - Under 768 px the workbench side panel, and under 1024 px the right panel,
    float over the canvas instead of sitting beside it (a tap outside closes
    them); opening one closes the other on a narrow screen, and both start
    closed there. On Home the side panel stacks above the work area under 768 px.
  - Modals, menus, tabs and selects are Headless UI (focus trap, Escape,
    arrow keys); icons are `lucide-react`. The panel and tool state lives in
    `features/ui-manager/stores/uiShellStore.ts`.
- **Modes.** Mow, Plan and Drive, switched in the side panel (Mow is the
  default and comes first); one store
  (`model/modeStore.ts`) holds the mode, and `config/modes/modes.ts` says what
  each shows. The mode decides the tool strip, the visible canvas layers and the
  right panel's content (Details while planning, Monitor in the other two);
  there is no separate view switch, and users can't switch layers.

  | Mode | Tool strip | Layers |
  |---|---|---|
  | Mow | plan job, start, pause, resume, go to point, follow path | areas, job path, progress, mower |
  | Plan | select (S), mowing area (Z), no-go area (O), delete (D), undo (Ctrl+Z), redo (Ctrl+Y) | areas |
  | Drive | record border, rewind, save as area; the [driving screen](#the-driving-screen) lies over the canvas | areas, mower, draft border |

  Plan works fully; the tools and their shortcuts work in Plan mode only, and
  leaving Plan puts the active tool away. Drive has the driving screen. The other tools of Drive and all of Mow are the shell only:
  they are inert (they stay in the Tab order and say in a tooltip what
  they will do) and their layers have nothing to draw yet. The behaviour comes
  with [#105](https://github.com/rmx-lt/rmx-server-app/issues/105) and
  [#106](https://github.com/rmx-lt/rmx-server-app/issues/106).
- **No algorithm providers.** The client does not connect to external algorithm
  providers: there is no provider, compute, debug, benchmark or performance
  monitor feature, and the only `fetch` calls go to the app's own
  API.

## Driving the mower

The app at `https://app.rmx.lt` drives the mower over two connections: the mower's
own Wi-Fi, and the server. Over the Wi-Fi, the browser opens the direct link of
[Mower-Protocol](Mower-Protocol#17-direct-link-wi-fi) §17, and the server takes no
part in it. The code is in `web/src/data/mower/`, and it follows
[Mower-Protocol](Mower-Protocol#51-the-same-commands-on-every-connection) 0.7 §5.1,
so that the screen works over any connection:

| File | What |
|---|---|
| `control.ts` | `MowerControl`, the one interface that the screen uses. It holds the rules below. Its `store` has the connection, the mower's state, the latest metrics, `driving`, who else drives, and the last message for the user |
| `channel.ts` | `MowerChannel`, what a connection to the mower does: connect, send a command and get its ack, send a setpoint, and report state, telemetry and events. What differs between the connections stays inside it: the control and the screen read `this` or `other` for who is in control, and get ready texts |
| `wifiChannel.ts` | The Wi-Fi: `wss://<mower>.direct.rmx.lt/link`. Only it knows the certificate and "another device took the link" |
| `serverChannel.ts` | The server: a WebSocket of its own to `/ws` ([Live driving](#live-driving)) |
| `autoChannel.ts` | Chooses between the two |
| `steering.ts` | Joystick position and maximum speed to a setpoint |
| `certificate.ts` | Brings the mower a newer certificate, in parts |

`web/src/features/drive/data/connection.ts` makes the connection, with the steps
that the screen shows while it does not connect.

**Which connection.** The app uses the Wi-Fi of the mower when it is there, else the
server. The top line shows which one: "over its Wi-Fi" or "over the server".

- When the connection in use is lost, the driving ends. The app uses the other one, if
  it is there, and the user presses Start again.
- The app changes from the server to the Wi-Fi only after the mower stood for
  1.5 s. While the mower moves, the app does not look for the Wi-Fi, because a new link
  closes the link of another phone.
- When another phone takes the link, the app goes on over the server and does not take
  the link back.
- `https://app.rmx.lt/?connection=wifi` or `?connection=server` allows only the one, for
  tests.

**Connection over the server.** The app asks every second if the server reaches the mower
(`mower_link`). It is not connected when the server does not answer for 2.5 s, when the
mower is offline, when the server has no broker, or when a mower that does not
stand reports nothing for 5 s.

**Connection over the Wi-Fi.**

- The channel connects while the driving screen is open. After a lost link or a
  failed attempt it tries again after 1.5 s. An attempt ends after 8 s.
- The mower sends telemetry 5 times per second. After 2 s without a message the
  app treats the link as lost, because a browser notices a lost Wi-Fi much later.
- A hidden page starts no attempt. When the page becomes visible again, the app
  connects at once, unless the link is open and alive.
- When another device takes the link, the mower closes the older one with code
  4001. The older app then waits until the user taps Connect. Without this
  rule, two open screens close each other without end.

**What keeps the mower still.** Nothing starts by itself:

- Setpoints go out only after the user pressed Start and while the mower
  reports `manual` under the control of this connection. The app sends 10 per second,
  also zeros, because the blade stops after 0.4 s without one. The app sends no new
  setpoint while an older one waits in the socket.
- A lost link, a hidden page, `stop`, a fault and another mode end the driving.
  The user presses Start again.
- Through the server, the mower stays in `manual` after a lost connection. The
  screen that drove can press Start again: the app sends `stop`, then
  `manual_start`. Another screen on the same connection reads that somebody else
  drives, and its user presses Stop first.
- When the page becomes hidden, or the user leaves the screen, the app sends
  `stop` if this screen drives the mower. It does not stop a mower that the other
  side or another screen drives. `stop` from the user always goes out, whoever is in control.

**Old values.** Through the server, telemetry comes only every 10 s in `idle`. When
the mower goes to `idle` or `fault`, the app forgets the speeds and the blade. The
screen shows "–" until the next values.

**Speed.** No wheel gets a speed above the slider. Speed and turn shrink
together, so the curve stays the same. The distance between the tire centers is
0.375 m ([Mower-Hardware](Mower-Hardware)). The mower has limits of its own
(`speed_limit`). When `max` or `manual` is below the slider, the app raises it to
the slider: at the start, and 0.4 s after the slider rests. A limit of 0 means
"no limit" in the contract, so the app never sends 0.

**Blade speed.** While the slider moves, the app sends one `blade` command at a
time, at least 0.2 s apart, and always the last value. After the blade went off
for any reason, the slider does not start it.

### The driving screen

The Drive mode shows it (`web/src/features/drive/`). On a phone and a tablet it
covers the canvas. On a laptop it is a card over the top of the canvas.

- **Connection line:** connected or not, and the mode of the mower. While there is
  no connection, it shows the steps to connect.
- **Which mower:** `mower-01`, unless the user chose another one. The choice
  appears with the steps when the server knows more mowers. It needs no server.
- **Start, then joystick.** Letting go stops the wheels, and the blade keeps its
  state. On a keyboard the arrow keys or W, A, S, D steer, and Space stops.
- **Sliders:** the maximum speed (0 to 1.5 m/s) and the blade speed (0 to
  3,000 RPM). The browser keeps both (`localStorage`, key `rmx:drive`), with the
  chosen mower and the end date of each mower's certificate.
- **Blade:** hold the button for 1 s to start it, tap it to stop it.
- **Stop** is always on the screen. When a panel or the settings cover the
  screen, the app stops the mower.
- The buttons act when the finger goes down, because a phone makes no click for
  a second finger while the first one holds the joystick.
  The click that comes after a lift does nothing, because the button can be another one by then.
- **The joystick keeps the hand.** Chrome ends the capture of a mouse when the page changes under it before
  its first move. The next move with the button down takes it again.
- **Condition** opens a window with what the mower answers to `status`, `network`,
  `memory`, `tasks` and `geometry` (§8, §8.1), over both connections. It also restarts
  the mower, in `idle` and `fault`. The window covers the stop button, so the app
  stops the mower that it drives. If the firmware does not know a command, the
  window says that it is too old.
- The screen of the phone stays on while the user drives.

The page does not set `viewport-fit=cover`, so the browser keeps it inside the
safe areas of the phone. The server sends no content security policy and no
`Permissions-Policy`. If one is added, it must allow `wss://*.direct.rmx.lt`, the wake
lock and the local network access.

### First run with the phone

Warning: lift the mower for the first run, because the wheels and the blade turn.

1. Switch on the mower and wait 10 seconds.
2. Turn on mobile data on the phone. The app comes over it.
3. In the settings of the phone, join the Wi-Fi `mower`. If the phone says that this network has no internet, stay on it.
4. Open Chrome, go to `https://app.rmx.lt` and log in.
5. Open a map, open the side panel and tap **Drive**.
6. When Chrome asks for the local network, allow it. The line at the top changes to **Connected to mower-01 over its Wi-Fi**.
7. Set **Max speed** to 0.30 m/s and tap **Start**.
8. Move the joystick and let it go. The wheels turn, then stop.
9. Hold **Hold to start the blade** for 1 second. Tap **Stop the blade** to end it.
10. Tap **Stop**. Wheels and blade stop.

If it does not connect, do the steps on the screen. The permission for the local
network is also in the settings of the phone, under Chrome.

When the phone locks or Chrome goes to the background, the mower stops. Afterwards
the app connects by itself, and you tap **Start** again.

### The certificate of the direct link

The certificate of `<mower>.direct.rmx.lt` ends after some weeks, and the mower
has no way to renew it. The infra stack renews it and puts the files on the
server. The app carries them to the mower
([Mower-Protocol](Mower-Protocol#17-direct-link-wi-fi) §17.6). The user does
nothing for it.

**Server** (`internal/mower/cert.go`). `GET /api/devices/{name}/direct-cert`
needs a session. It reads `<DIRECT_CERT_DIR>/<name>/fullchain.pem` and
`privkey.pem` at each request, because the files change while the server runs.

- `after` is the end date of the certificate on the mower (Unix time). When the
  server has none that ends later, it answers 204. So the private key leaves the
  server only when the mower needs it.
- 200 has `cert_until` and `pem`: the private key, the certificate of the mower,
  then the intermediate ones.
- 404: no directory is set, or the mower has no files.
- 500: the key does not fit the certificate, or a file is not readable. This can
  occur for a moment while the infra stack replaces the files.
- Every answer has `Cache-Control: no-store`. The key is in no log and no error.

**App.** The Wi-Fi channel does this alone. It asks the server once for each connection, when the mower is in
`idle` or `fault`, and sends the text in parts of 2,048 characters. If the mower
leaves these modes before the last part, the app tries again when the mower stands.
The next connection uses the new certificate. The app never stores the key.

- The app says nothing when it works. When the certificate has less than 14 days
  left and the app could not replace it, the screen shows the end date.
- When there is no connection, and the last known certificate ended or the
  app never connected to this mower, the steps name the USB command `cert`. With
  it, the user stores a certificate by hand.

## Repository layout

The layout keeps boundaries checked by tests and lint, not by convention, so
new domains and the ported blade-terminal client fit without a later move.

### Go

```
go.mod, go.sum          Go module (go 1.26), staticcheck pinned as a tool
cmd/rmx-server/         main: serve, healthcheck, user and token commands (imports app only)
cmd/gen-ts/             TypeScript generator; reads internal/api only
cmd/devsim/             simulated mower for local development (config for .env, paho)
dev/                    local broker config; run.ps1 starts the whole local environment
internal/
  app/                  composition root: construct, wire, start/stop, health, static files, CLI
  buildinfo/            Version (the -ldflags target)
  core/                 leaf types: DeviceID (+ validation), UserID, CurrentUser, context accessors
  api/                  browser contract: REST + WebSocket types, unions, error codes; one file per domain
  config/ apperr/ clientip/
  chunk/                the binary frame of a file in chunks (transfer sends, mower receives)
  deviceca/             signs the login certificates of mowers, writes the revocation list
  ratelimit/            growing wait after failures, and budgets that refill
  db/                   pool, migrations, DBTX (pool or transaction), InTx
  events/               generic in-process bus; a slow subscriber is dropped
  httpx/                Router with Public() / Protected() only, JSON helpers
  mqtt/                 broker client, topic grammar <prefix>/<device>/<suffix>, suffix → handler
  ws/                   connections, op → handler routing, event push
  auth/ transfer/       domains (planning/ and mower/ too), files:
                          service.go, store.go (all SQL, takes db.DBTX), http.go, ws.go,
                          mqtt.go (device payloads + topic suffixes), as far as the domain needs them
                          (transfer/ serves chunks; mower/ also holds the command sender,
                          the drive and monitor streams, the caster settings,
                          the one-time codes: enroll.go, enroll_http.go, and the
                          logs and crash reports: logs.go, crash.go, redact.go;
                          geometry.go: the shape of each mower)
  integration/          harness (fresh database, own topic prefix, logged-in client)
                          + one _test.go per domain
  arch/                 arch_test.go: the import rules below; contracts_test.go: the Module map
migrations/             one goose sequence; new files <timestamp>_<domain>_<what>.sql (the first four predate this)
```

Import rules (default deny: `internal/arch/arch_test.go` lists every package
with its layer, from `go list`; a package that is not listed fails the test):

- **Leaves** (`core`, `api`, `buildinfo`, `migrations`) import nothing internal.
- **Platform** (`config`, `db`, `events`, `httpx`, `mqtt`, `ws`, `apperr`,
  `chunk`, `clientip`, `deviceca`, `ratelimit`) imports leaves and other platform packages, never a domain.
  (`apperr` imports `api` for the error codes.)
- **Domains** import platform and leaves, never another domain. A
  cross-domain need is a small interface declared by the consumer (the way
  `mower.Publisher` is satisfied by `*mqtt.Client`), satisfied by the other
  domain and injected by `app`. See [Module map](#module-map) for every link.
- Only `app` and `integration` import everything. `cmd/rmx-server` imports
  only `app`, `cmd/gen-ts` only `api`, `cmd/devsim` only `config` (for `.env`).
- Each table has one owning domain; a foreign key to another domain's table
  needs a declared link, cross-domain queries are not allowed. A cross-domain write uses `db.InTx`
  and passes the transaction to both stores. Events are published after the
  commit; state that must survive (such as a command's ack or expiry) lives
  in the database, not on the bus.
- Domains do not import `events` until an event is declared in the Module map.
- Third-party fences: paho only in `mqtt`, coder/websocket only in `ws`, pgx
  (and goose) only in `db` and in the domains' `store.go` files. The
  integration tests are exempt: they play the browser and the devices. `cmd/devsim`
  may use paho too: it plays a device.

Not used, on purpose: several Go modules, `pkg/`, an interface around every
store, an outbox or external bus, an ORM, OpenAPI, sqlc (for now),
per-domain migration folders.

### Module map

What each domain owns and every link between modules, as of November 2026
(analysis: rmx-server-app#172). `internal/arch/contracts_test.go` holds the
same as data (`contracts`, `links`) and checks it (rmx-server-app#173):

- every table the migrations leave has one owner, and a domain's string
  literals name only its own tables;
- a foreign key between two domains' tables needs a link;
- a domain uses only its own `api` files and the shared ones; every `api` file
  is shared or owned;
- the arch test registers each domain on its own MQTT client and compares
  `Client.Routes()` with the contract; a domain publishes only on suffixes its
  `mqtt.go` builds (listed in `mqttPublished`); no suffix has two domains, and
  `mqtt.Client` panics on a second handler for one; a suffix inside another
  domain's tree needs a link;
- each integration test file has one `// Covers: <label>` line: a domain,
  `app`, or a linked pair `a+b` (a test for a pair goes in that pair's file).

A new link is a line in `links` with the reason, and a line here.

| Domain | Tables | `api` file | MQTT in (below `<prefix>/<device>/`) | MQTT out | HTTP / WebSocket |
|---|---|---|---|---|---|
| `auth` | `users`, `sessions`, `upload_tokens` | `auth.go` | none | none | `/api/auth/*` |
| `planning` | `maps`, `user_settings` | `planning.go` | none | none | `/api/maps*`, `/api/settings*` |
| `mower` | `devices`, `catalogue_parts`, `catalogues`, `device_events`, `metric_latest`, `telemetry`, `commands`, `ntrip_sent`, `mower_certs`, `mower_codes`, `mower_logs`, `crash_reports`, `mower_geometry` | `mower.go`, `command.go`, `enroll.go`, `logs.go`, `geometry.go` | `status`, `state`, `telemetry`, `event`, `metrics/#`, `cmd/ack`, `monitor`, `log`, `crash/info`, `crash/chunk`, `crash/res` | `cmd`, `drive`, `crash/req`, `crash/done` | `/api/devices*`, `/api/ntrip`, `/api/mower-codes*`, `/api/device-ca/*`; WS ops `devices`, `device`, `metric_history`, `drive`, `monitor_watch`, `monitor_unwatch`; pushes |
| `transfer` | `paths`, `firmware_images` | `firmware.go` | `<set>/req` for `fw`, `path` | `<set>/chunk`, `<set>/res` | `/api/firmware*` |

Shared, owned by no domain: `api.go`, `ws.go`, `union.go`, `app.go` in `api`
(error codes, the WebSocket envelope, `ping`, health); `<prefix>/status/server`
(the `mqtt` client's last will); `/health`, `/ws` and the static files (`app`).

Links between modules (all made in `app`, none by a domain itself):

- **Domain → domain: none.** No domain calls, imports or sends events to
  another. One declared link:
  - `planning` – `auth`: `maps` and `user_settings` have a foreign key to
    `users` (cascade on delete).
- **`auth` → platform:** `ws.New` gets `auth.SessionValid`, `httpx.NewRouter`
  gets `auth.RequireSession`, and `auth.CheckOrigin` wraps the whole handler.
- **`transfer` gets two functions:** `mower.FirmwareInUse` (the versions that must
  stay) and `auth.RequireUploadToken` (the middleware of the upload route).
- **`mower` → `ws`:** registers its WS ops and pushes device updates through the
  `ws.Server` it gets in `mower.New`.
- **`mower`, `transfer` → `mqtt`:** register their suffixes (`mower.Register`,
  `transfer.RegisterMQTT`); `mower` publishes through `Connect(*mqtt.Client)`.
- **`config` → domains:** `mower.SetNTRIP` gets `config.NTRIP` and the MQTT
  password; `transfer.New` gets the fingerprint of the firmware key; `mower.SetDeviceCA` gets
  the `deviceca.CA` that `app` opened.
- **`events`:** used only inside `ws` (push to connections). Domains publish no
  events today.

Hidden coupling found by the analysis, and what the checks do with it:

- `mower` built its outgoing suffixes inline; now `mower.CommandTopic` and
  `mower.DriveTopic` in its `mqtt.go`.
- One `api` file per domain and table ownership were conventions only; both
  are checked now.
- `paths` has no writer outside the tests (`transfer.StorePath`). It stays in
  `transfer` until path generation lands; the domain that then writes paths
  does so through an interface `transfer` declares, wired by `app`.

Domains stay as they are: `mower` is the largest, but its parts (ingest,
commands, drive, monitor, caster settings) share `devices` and the topic trees,
so splitting it would add links without removing one. Revisit when one part
gets tables and topics of its own.

### web/

```
web/                    React 19 + TS on Bun (same toolchain as blade-terminal)
  public/index.html     HTML entry (Bun HTML import)
  dev/server.ts         dev server: HMR + proxy to rmx-server
  scripts/build.ts      production build → dist/
  src/
    app/                main, App, login gate, WebSocket keep-alive
    layouts/            the shell: home-window/, PageWindow (a page of one column), approve-window/ (the code of a mower), update-window/, workbench-window/ (side-panel, top-bar, canvas, right-panel, settings), bottom-bar/, account/; composes features
    features/<name>/    {components,hooks,stores,data,utils,types}; auth + the blade-terminal features
    model/              state several features share (the open map, the map list, the page: Home, workbench, the code or the update of a mower, the connection)
    data/               the functions features call
      api/              http + WebSocket clients; generated/ (cmd/gen-ts output, committed)
      planning/         maps (load, save, conversion to the wire format), settings
      mower/            the driving controls and the channels to the mower
    components/         generic widgets only (ui/ Button, Modal and Step, tooltip/, tool-strip/, settings-panel/ rows, inspector-panel/ rows and tabs, confirmation modal)
    hooks/ utils/ config/ styles/ assets/
    testing/            simMower.ts and simServer.ts, the simulated mower of the driving screen and a server in front of it (dev server and tests only)
```

Folders are created when the first file needs them.

Rules, enforced by `bun run lint` (`web/eslint.config.mjs`, with
eslint-plugin-boundaries):

- Layers import one way: shared (`components`, `hooks`, `utils`, `config`,
  `styles`, `assets`, `testing`) → `data` → `model` → `features` → `layouts`
  → `app`. Every file under `src/` belongs to a layer.
- Features don't import other features, except into an allow-list
  (`canvas-editing`, `ui-manager`); anything else they share moves to `model/`.
- Only `src/data/` imports the generated wire types (`@/data/api/generated`);
  the rest imports the types `data/api` exports.
- No `index.ts` re-export files; imports use the `@/` alias; tests sit in
  `__tests__/` next to the code.
- When data moves between the browser and the server, only `data/` changes.

The React Compiler rules of eslint-plugin-react-hooks are errors too: derive
state instead of syncing it in an effect (or adjust it during render when a
prop changes), and write `ref.current` in an effect, never during render.

### Other files

```
compose.dev.yaml, dev/mosquitto/  local/CI stack: TimescaleDB + Mosquitto
package.json                      only `bun run dev` (runs dev/run.ps1); no dependencies
Dockerfile                        multi-stage: bun build + go build → distroless/static
.github/                          CI workflow, Dependabot
```

## Local development

You need Docker Desktop, Go (the version in `go.mod`), and Bun. No Node or npm.

From the repo root:

```powershell
bun run dev             # stack + Go server + web dev server + simulated mower
bun run dev -NoSim      # without the simulated mower
bun run dev -SimSet fix=rtk_float,drop-acks=2   # start it with switches set (below)
bun run dev -ResetDb    # drop the dev database first (fresh migrations)
```

It runs `dev/run.ps1` (root `package.json`). Then open
<http://localhost:3000/> and log in as `dev` / `123` (`DEV_USER` in `.env`
renames the login). The script:

- creates `.env` from `.env.example` when it is missing;
- refuses to start when port 8080 or 3000 is taken (a leftover server would
  answer instead), and names the process;
- starts TimescaleDB + Mosquitto (`compose.dev.yaml`; they keep running after
  Ctrl+C, stop them with `docker compose -f compose.dev.yaml down`);
- builds `rmx-server` and `devsim` into `.dev/` (gitignored), creates the dev
  login and sets its password to `123` directly in the dev database (the
  12-character minimum stays for real logins);
- runs the web dev server (hot reload), the server and the simulated mower in
  one terminal. On every saved `*.go`, `migrations/*.sql`, `go.mod`, `go.sum` or
  `.env` it rebuilds and restarts the server and the mower; a build error
  waits for the next save. Ctrl+C stops all three;
- makes test images in `.dev/firmware/` (`1.1.0.bin`, `1.2.0.bin`) with
  `devsim firmware`;
- makes test certificates in `.dev/ca/` with `devsim ca` and sets `DEVICE_CA_DIR`
  and `DIRECT_CERT_DIR`, when neither of the two is set.


**Simulated mower** (`cmd/devsim`). One device on the local broker, written from
wiki [Mower-Protocol](Mower-Protocol) (not from firmware or server code), so a
server and an app built against it work with the real mower. It implements
version 0.7 of the contract, except the metric `direct.rssi`. The
bridge link between the boards (§14) is not simulated.

- **Connection.** Logs in as `test-device`, client id `<name>` (default
  `mower-sim`, `DEVSIM_NAME` or `-name`), keep-alive 15 s. `status` is
  `online` after every connect, with the last will `offline`. State and
  catalogue are published when the server link is up (§4.2): the broker
  connection works **and** the retained `mower/status/server` says `online`, so
  with no server running only the status appears. A server that stops or
  crashes counts as a lost link too.
- **Data usage and corrections** (§7.2, §13): the byte counters, counted per topic
  as whole MQTT packets, and the signal, both sent every 60 s (`-usage-period`
  changes it, and the catalogue says so). `ntrip_set` starts the counted traffic
  of the corrections and `ntrip_clear` ends it. The caster settings are not kept,
  only that there are some.
- **Firmware update** (§6): `ota` pulls `<version>.bin` over `fw/…` in 4096-byte
  chunks (one request open, a new one after 10 s, five retries), checks size,
  SHA-256, project, chip and version of the image, restarts into it and sends the final ack when the new
  image has reached the server.
- **Acks** (§5): the error codes and the 2-minute memory of command ids. Reliable
  messages are held while the connection is down (60 s, 64 KB).
- **State machine** (§7 to §11): the table of §8 (every command in every
  mode, `wrong_mode` otherwise), retained state, telemetry at the periods of its
  catalogue (at least 10 s in `idle`) with every key of §16.4 linked, events
  with `boot` and `seq`, live driving on `drive` (the setpoint rules
  and the 0.4 s timeout of §9), border recording in batches (§10), `follow`
  (`reverse`, `type`; `transit` when it is absent, `bad_request` for an unknown
  type), and paths: `path_start` downloads `<path>.json` over
  `path/…`, checks size and SHA-256, drives to the start with the
  blade off and follows the segments, the blade on for `edge` and `fill` and off
  for `transit` (a segment with another type ends the path with `bad_path`); `path.point` counts the points reached, `path.points` is the length of the file, and
  `from_point` continues. Pauses for command, link or fix (§7.1), faults,
  and monitor streams with the budget of 400 values per second.
- **Condition** (§8, §8.1, §19.2): `geometry` answers with the example of the
  contract, and the wheels turn as its track width and wheel diameter say. `status`, `tasks`, `memory` and `network` answer in every mode, also
  during an update, with the same numbers as the telemetry. `log_level` keeps the
  level and its end time, and `status` shows it.
- **Logs and crash reports** (§19): log lines about its start, link, faults and
  commands, with the buffer and the limits of the contract. The switch `crash`
  makes a report in the form of a core dump, with made-up secrets in it, and
  restarts the mower. The mower keeps the report until `crash/done`.
- **Speed limits** (§7.1, §8): `speed_limit` is allowed in every mode and applies
  at once, to a running path (each segment is driven at the limit of its type)
  and to live driving (`v` is limited by `manual` and `max`, both ways). The
  speed is never above the limit of the type, nor above `max`; a limit of 0 is
  no limit, and with `max` at 0 as well the mower uses its top speed, 0.6 m/s
  (the one top speed of the simulator, also the ceiling for larger limits). The
  firmware defaults, which `null` returns to: `max` 0.6, `transit` 0.6, `edge`
  0.3, `fill` 0.5, `manual` 0.6 m/s. The limits are reported in the state, kept
  with the boot counter (so they survive a restart), and the ack's `result` is
  the object as it now is.
- **Motion model.** A differential drive following the live setpoints or the
  path: up to 0.6 m/s with acceleration limits, a heading that is only reported
  while moving (one antenna), a position around a fixed origin (54.687157,
  25.279652) in degrees with 8 decimals, a battery that drains with the load
  (150 Wh), and voltage, current and power that follow the load. The blade
  spins up to the `rpm` of the command `blade`, or to 2900 rpm on a path, and down.
- **The boot counter** and the running firmware are kept in
  `.dev/devsim-<name>.json`, so restarting devsim is a reboot of the mower:
  `boot` grows and counters start again; the speed limits stay. `-state -` keeps them in memory;
  delete the file to start from boot 1.
- **Not simulated:** the direct link itself (the switch `direct-link` has its effect
  on the server's side), the NTRIP connection itself (its byte counts are), the fix following the corrections (it follows
  the `fix` switch, default `rtk_fixed`).

**Switches** provoke the edge cases. Set them at start with `-set name=value`
(`bun run dev -SimSet`), or on the running mower with
`go run ./cmd/devsim ctl <name> <value>` (the control endpoint listens on
`127.0.0.1:18090`; `-control` changes it):

| Switch | Does |
|---|---|
| `drop-acks N` | the next N acks are not sent (lost acks); the server's repeat gets the remembered ack |
| `link down` / `link up` | the mower is cut off from the server: `status` `offline`, nothing sent or received, reliable messages held; after 10 s the mower treats the link as lost |
| `direct-link on` / `off` | a phone takes control over the direct link (only in `idle`): mode `manual`, `control` `link`, and the server gets `not_in_control` for every command except `clear_fault` and those that work in any mode (`stop`, `speed_limit`, `status`, …). `off`: the phone leaves, and the mower goes to `idle` if the phone controlled it |
| `fix none`, `single`, `dgps`, `rtk_float`, `rtk_fixed` | fix loss: a path pauses after 3 s, recording takes no points below `rtk_float` |
| `fault motor_stall`, `blade_stall`, `internal`, or `fault none` | the mower detects a fault; `clear_fault` fails while the cause is there |
| `battery <pct>` | sets the battery level; it never blocks the mower |
| `signal <dBm>` | the modem's signal; an `ota` below -105 is refused with `low_signal` |
| `ota-rollback on` | the next update does not confirm: the old image runs again, final ack `rolled_back` |
| `download-delay <ms>` | the mower waits this long before it asks for the next part of an image; 370 is about the speed of LTE |
| `old-firmware on` / `off` | the mower answers `unknown_cmd` to `geometry`, `status`, `tasks`, `memory`, `network` and `log_level`, like firmware from before these commands |
| `log <text>` | the mower writes a log line with the level `warning` |
| `log-flood N` | N full log messages at once, against every limit |
| `drop-logs N` | the next N log messages are lost |
| `crash <bytes>` | the firmware crashes: a report of 1024 to 262144 bytes, and a restart |
| `drop-chunks N`, `repeat-chunks N`, `cut-chunks N` | the next N parts of a report are lost, sent twice, or cut in half |
| `damage-chunks N` | one byte in the next N parts is wrong; only the SHA-256 of the report shows it |

`go run ./cmd/devsim send <cmd> [key=value ...]`
publishes a command as the `app` login, standing in for the server, and prints
the acks up to the final one (a value is JSON when it parses as JSON):

```powershell
go run ./cmd/devsim send manual_start
go run ./cmd/devsim send follow 'points=[[54.68722,25.27965]]' type=edge
go run ./cmd/devsim send speed_limit 'limits={"edge":0.2,"max":null}'
go run ./cmd/devsim ctl fix rtk_float
go run ./cmd/devsim -name mower-02                     # a second mower
```

**A simulated mower that needs a code.** `devsim enroll` plays
[Mower-Protocol](Mower-Protocol) §18, separate from the simulated mower that
`bun run dev` starts:

```powershell
go run ./cmd/devsim enroll                        # start it while bun run dev runs
curl -X POST http://127.0.0.1:18092/expire        # its certificates count as ended
```

1. Open <http://127.0.0.1:18092/>. This is the page of the mower. It shows a code and a
   link. As on the real mower, it asks for a code only while its page is open.
2. Follow the link and approve the code, for example as `mower-test-1`.
3. The mower collects its certificates, does the checks of §18.4 and runs as the
   simulated mower with that name.

It keeps the certificates in `.dev/devsim-certs.json`. Delete the file to start as
a new mower. The local broker has no TLS, so the login to the broker still uses
`test-device`.

`devsim firmware 1.3.0 1.4.0` makes more test images in `.dev/firmware/`, in the
format of the real ones. Upload them in the app. `-size` sets their size.

`devsim ca` makes what the server needs: the link certificates of `mower-test-1` and
`mower-test-2` (`-names` changes them) from a test root, and an empty folder where the
server makes [its own CA](#the-ca-of-the-server). Do not use the name of a real mower here. The app brings a
newer link certificate to the mower, and a test certificate breaks its direct link.

The server stores what the mower reports ([Mower ingest](#mower-ingest)),
sends commands and live-driving setpoints and serves chunk transfer
([Mower commands](#mower-commands)): `POST /api/devices/<name>/commands` with
`{"cmd":"manual_start"}` reaches the simulated mower and its ack comes
back in the command's state. An `ota` needs an uploaded version, a path
a row in the `paths` table (`transfer.StorePath`). `devsim send` and the tests
([Tests and checks](#tests-and-checks)) play the server's part without it.

The real board connects only to the VPS broker (port 8884, client
certificate), so testing with it means a production deploy.

To try MQTT like a device, use any MQTT client on `127.0.0.1:11883` as
`test-device` with the `TEST_DEVICE_PASSWORD` from `.env`
(`test-device-dev`), publishing to `mower/<name>/fw/req` (needs
an uploaded version), watching the server's commands on `mower/<name>/cmd`, or watching `mower/status/server`.

Local ports (chosen so they don't clash with a Postgres or Mosquitto
installed on the PC):

| Port | What |
|---|---|
| 3000 | Bun dev server (web app with hot reload) |
| 8080 | rmx-server |
| 55432 | TimescaleDB (`postgres://app:db-dev@127.0.0.1:55432/app`) |
| 11883 | Mosquitto, plain MQTT (the server and test devices) |

**How the web dev server works.** It is `web/dev/server.ts`:
`Bun.serve` with an HTML import of `public/index.html`, so Bun bundles the app
on the fly with hot module reloading and Tailwind (`bun-plugin-tailwind` in
`bunfig.toml`). The same server proxies `/api/*`, `/health`,
and the `/ws` WebSocket to rmx-server (passing
on the session cookie and `Origin`, which rmx-server checks)
(`BACKEND_URL`, default `http://127.0.0.1:8080`). The browser sees a
single origin with the same paths as production, so there is no CORS and no
environment-specific URL in the client code.

**Simulated direct link.** The web dev server also plays the Wi-Fi side of the
mower (`web/src/testing/simMower.ts`): all of
[Mower-Protocol](Mower-Protocol#17-direct-link-wi-fi) §17, version 0.7. It is
not the simulated mower on MQTT (`cmd/devsim`), and the two share nothing. A development build of the app opens
`/link` on the dev server in place of the mower's name. The choice is made at build time
(`NODE_ENV`), and a test makes sure that the production build has neither the
simulator nor that address.

Open `http://localhost:3000/?connection=server` to drive `cmd/devsim` through the real
server. Choose its name, `mower-sim`, in the steps that the screen shows. With the environment variable `SIM_SERVER=1`, the web dev server plays a
simulated server for its own simulated mower instead
(`web/src/data/mower/testing/simServer.ts`). The browser test uses that. `GET /sim` shows what it does, and a `POST`
provokes what can go wrong:

```powershell
curl http://localhost:3000/sim                          # mode, wheels, blade, commands
curl -X POST "http://localhost:3000/sim?wifi=silent"    # the Wi-Fi is gone, and nothing tells the app
curl -X POST "http://localhost:3000/sim?wifi=down"      # the connection breaks
curl -X POST "http://localhost:3000/sim?wifi=up"        # it is back
curl -X POST "http://localhost:3000/sim?fault=motor_stall"
curl -X POST "http://localhost:3000/sim?server=start"   # the server takes control
curl -X POST "http://localhost:3000/sim?link=start"     # a phone on the Wi-Fi takes control
curl -X POST "http://localhost:3000/sim?internet=down"  # the browser loses the server (also silent, up)
curl -X POST "http://localhost:3000/sim?battery=12"
curl -X POST "http://localhost:3000/sim?certDays=5"     # its certificate ends in 5 days
```

Stop the stack with `docker compose -f compose.dev.yaml down` (add `-v` to
also delete the database volume).

Run the production image against the dev stack:

```powershell
docker build -t rmx-server-app:local .
docker run --rm -p 8080:8080 `
  -e DATABASE_URL=postgres://app:db-dev@host.docker.internal:55432/app `
  -e MQTT_HOST=host.docker.internal -e MQTT_PORT=11883 `
  -e MQTT_USERNAME=app -e MQTT_PASSWORD=app-dev `
  -e ALLOWED_ORIGINS=http://localhost:8080 `
  rmx-server-app:local
```

Then open <http://localhost:8080/>.

## Tests and checks

| What | Command |
|---|---|
| Format | `gofmt -l .` (prints nothing when formatted) |
| Lint | `go vet ./...` and `go tool staticcheck ./...` |
| Unit tests | `go test -race ./...` |
| Integration tests (needs the compose stack and `.env`) | `go test -tags integration -count=1 ./...` |
| Regenerate TS types | `go run ./cmd/gen-ts` |
| Web lint (incl. layer boundaries) / types / tests / build | `cd web; bun run check` (lint, typecheck, `bun test`, build) |

`bun test` drives the simulated mower through the control interface, over a real
WebSocket (`web/src/data/mower/__tests__/`): a lost link, a hidden page, a second
device, rejected commands, the blade and the speed limits. `control.test.ts` runs
the same steps over the direct link and through a simulated server.
`wifiChannel.test.ts` tests the certificate.

### Browser test

`bun run e2e` (in `web/`) uses the driving screen in the installed Chrome at three
sizes: a phone upright, a phone on its side (both with touch, also two fingers)
and a laptop with a mouse and a keyboard. The phone upright and the laptop do the
same steps again through a simulated server, also with a second browser. Bun drives the browser itself
(`Bun.WebView`), so the test needs no package. It starts the web dev server with
its simulated mower and a small stand-in for the server (`web/e2e/backend.ts`).
It needs no Docker. It needs `openssl` (on Windows, the one of Git), which makes
the test certificates. Screenshots go to `web/e2e/screenshots/`. CI runs it in the
job **client**.

`TestDrivingScreenInABrowser` in the integration tests runs the same steps against
the real rmx-server with `cmd/devsim`. It needs Bun (without it, the test is skipped
outside CI) and the packages of `web/`. It sets `E2E_SERVER`, `E2E_DEVSIM` and
`E2E_PORT`.

The same test runs against the real app and the **real mower**. Warning: lift the
mower first, because the wheels and the blade run. Then set these variables and
run `bun run e2e`:

| Variable | Value |
|---|---|
| `E2E_URL` | `https://app.rmx.lt`. When it is set, nothing is simulated |
| `E2E_USER`, `E2E_PASSWORD` | A login of the app |
| `E2E_WIFI_UP`, `E2E_WIFI_DOWN` | Optional commands (PowerShell, or `sh` outside Windows) that join the Wi-Fi of the mower and go back to the internet. The test loads the page after `DOWN` and connects after `UP`. Without them, the computer must reach both at the same time, and the test of the lost Wi-Fi is skipped |

`bun run e2e -t "laptop"` runs one size, over both connections. With
`-t "laptop through the server"`, only the second one runs. The tests of one size share the page, so
one test alone (`-t "laptop the blade"`) does not work.

`bun run e2e:approve` (in `web/`) tests [the page for the code](#the-page-for-the-code)
in the same browser, on a phone and on a laptop. It uses the real server, the
database, the broker and `devsim enroll`, so it needs Go and the compose stack. It
makes its own database, topic prefix and test certificates. It does a first setup, a new
setup after the certificates ended, and a setup with the keyboard only. It also
tests wrong, used and old codes, a name without a link certificate, a server
without a CA, and too many wrong codes. It takes about one
minute. CI runs it in the job **integration**.

`bun run e2e:update` tests [the update page](#the-update-page) the same way, with the
simulated mower and its test images. It uploads files, updates the mower, closes
the page during the download, and then lets an update roll back. It also tests a weak
signal, an empty battery and a fault. It takes about 90 seconds. The two tests share
`web/e2e/site.ts`, which starts the real server. CI runs it in the job **integration**.

`go test ./...` includes the import rules (`internal/arch`) and the public-route
allow-list (`internal/app`).

The integration tests (`internal/integration/`: `harness_test.go`, then
`app_test.go`, `auth_test.go`, `commands_test.go`, `mower_test.go`, `planning_test.go`, `transfer_test.go`, `firmware_test.go`, `devsim_path_test.go`, `devsim_commands_test.go`, `devsim_drive_test.go`, `browser_test.go`) start the real
server on a random port; each test creates a fresh migrated database, and uses
its own MQTT topic prefix, so they run in parallel (`t.Parallel()`; all but the
caster-settings test, which swaps the default logger to read the log). They cover the WebSocket
ping, chunk transfer (a path file from the `paths` table and a firmware image side by side, a path id that is not in the table, every chunk
checked against the file's SHA-256, the two sets kept apart), the commands
(an ack, the resend of a lost ack after 5 s with the same id, open commands
failed by a new boot, the parameters of `blade`),
live driving, a monitor stream that runs only while watched, the caster settings
sent once and on change (the password only on the wire), health, that the records routes and
tables are gone, the retained server status and graceful shutdown, and the
login: wrong
password and unknown user, protected routes (REST, WebSocket)
without, with a forged and with a duplicated cookie, expired and idle
sessions, logout and "log out everywhere", password change, session
fixation, foreign `Origin`s (REST, login, WebSocket) and the rate limit; and
the planning API: a map's create/read/update/delete, area counts per
category, the checks on zones (at least one, name length, unique ids), the revision conflict, invalid input, that users can't see each
other's maps, and settings; and the mower domain: a simulated mower publishes
state, catalogues, telemetry and events, and the API and WebSocket show the
device, its keys, latest values, the history of a gauge and of a counter across
a restart, an incomplete catalogue that is not used, duplicate events that are
dropped, and the topics of the time before protocol 0.5, which do nothing.

The simulated mower has its own tests in `cmd/devsim`. The unit tests run the
mower on a fake clock and play the server over the same topics: the state
machine of [Mower-Protocol](Mower-Protocol) §8 (every command in every mode),
the command id memory and lost acks, who is in control, the blade speed, live driving and its 0.4 s timeout,
recording, paths with chunk download and retry, pauses and faults, monitor
streams and their budget, and the catalogue checked against §16.4 and §16.5.
`e2e_integration_test.go` (in the integration run) starts devsim against the
compose Mosquitto on a private topic prefix and plays the server: retained
`mower/status/server`, commands and repeated ids, driving, recording, a path
and a firmware update served over chunk transfer, and the switches. The integration run also builds devsim and runs it against the
real server: a path stored in the table is downloaded in chunks and followed,
and a path with all three segment types is followed with the blade on only for
`edge` and `fill`, while a `speed_limit` sent during the path changes the speed
at once and shows in the state (`devsim_path_test.go`). `devsim_commands_test.go`
sends every command that a user may send from the API to the simulator, and
checks the answers and the errors: a wrong mode, the direct link in control,
paths and updates that fail, older firmware, and what the API refuses.
`devsim_drive_test.go` measures how fast the mower stops ([Live driving](#live-driving)),
and lets two browsers drive. `slow_database_test.go` drives and stops while the tables are locked.
`firmware_test.go` covers the versions: who can upload, every kind of file that is
refused, an upload that breaks off, uploads at the same time, the versions that
stay, and an update of the simulated mower to an uploaded version. A script updates the
simulated mower with a token only: a version that works, one that rolls back and a damaged one.
A local web server plays GitHub. The unit test of the image check uses a file from `esptool`.

**Queries** are plain SQL strings checked at run time by the integration tests,
so after changing one, run them.

## CI/CD

`.github/workflows/ci.yml`, on pull requests to `development` and pushes to
`development` (a newer push cancels the older run). The four job names are the
required checks; a `development` → `production` PR reuses their results, so
`production` gets no CI run of its own.

1. **go**: gofmt, `go vet`, staticcheck, `go test -race` (with the import rules), TS types up to date.
2. **client** (the web app in `web/`; the job keeps its name, a required check): `bun install --frozen-lockfile`, eslint, tsc, `bun test`, build, the [browser test](#browser-test).
3. **integration**: `compose.dev.yaml` up, integration tests.
4. **image**: builds the Docker image (cached in the GitHub Actions cache), in
   parallel with 1–3. Never pushed.

`.github/workflows/deploy.yml`, on every push to `production` except wiki-only
changes, and by hand (`workflow_dispatch`, from `production`) to redeploy:
builds the image, pushes it as `sha-<short>` and `production`, then sends the
tag to the VPS (see below).

Dependabot (`.github/dependabot.yml`) opens weekly updates for Go modules, the
web app (`web/`, bun ecosystem: `package.json` + `bun.lock`), GitHub Actions and the
Dockerfile's base images.

## Deployment

This is the contract the VPS side (repo `rmx-server-infra`) can rely on.

**Image:** `ghcr.io/rmx-lt/rmx-server-app`, public, linux/amd64. (Images up to
2026-11-13 were published as `ghcr.io/rmx-lt/rmx-backend-probe`, the repo's old name.)

| Tag | Meaning |
|---|---|
| `sha-<short>` | every push to `production` (deploy this one: immutable) |
| `production` | latest `production` |

**Container:**

- Listens on **`0.0.0.0:8080`** (HTTP; TLS is Caddy's job). Publish no port;
  Caddy reaches it over the Docker network.
- Runs as uid **65532** (distroless `nonroot`), no shell. Needs no volumes
  unless `DIRECT_CERT_DIR` or `DEVICE_CA_DIR` is set. Mount `DIRECT_CERT_DIR` read-only. This uid must be able to read the files.
  `DEVICE_CA_DIR` must be a folder that this uid owns, with mode `0700`.
- `HEALTHCHECK` built in (`/app/rmx-server healthcheck` → `GET /health`).
- Stops cleanly on SIGTERM (closes WebSockets, publishes MQTT `offline`).
- Memory: about 15 MB at idle; a login briefly needs ~20 MB more (Argon2, one at
  a time). `mem_limit: 64m` is enough: the image sets `GOMEMLIMIT=40MiB` so the
  Go garbage collector gives memory back early (measured about 35 MiB with 30
  parallel logins).
- Networks: `backend` (database) and `edge` (Mosquitto, Caddy).

**Environment:**

| Variable | Required | Example (VPS) | Notes |
|---|---|---|---|
| `DATABASE_URL` | yes | `postgres://app:…@db:5432/app` | migrations run at start. No TLS (internal network). |
| `MQTT_HOST` | yes | `mosquitto` | plain MQTT on the internal network |
| `MQTT_PORT` | no | `1883` | default 1883 |
| `MQTT_USERNAME` | yes | `app` | ACL: readwrite `mower/#` |
| `MQTT_PASSWORD` | yes | (secret, server-side `.env`) | never logged |
| `ALLOWED_ORIGINS` | **yes** | `https://app.rmx.lt` | comma-separated origins of the page. Others can't log in, change data or open the WebSocket (403). The server doesn't start without it |
| `LOG_LEVEL` | no | `info` | `debug`, `info`, `warn` or `error`. The Rust version's `RUST_LOG` is ignored |
| `BIND_ADDR` | no | `0.0.0.0:8080` | already set in the image |
| `MQTT_CLIENT_ID` | no | `rmx-server` | must be unique on the broker |
| `MQTT_TOPIC_PREFIX` | no | `mower` | |
| `DB_MAX_CONNECTIONS` | no | `5` | |
| `STATIC_DIR` | no | `/app/static` | already set in the image |
| `DIRECT_CERT_DIR` | no | `/certs` | certificates of the direct links: `<mower>/fullchain.pem` and `<mower>/privkey.pem`. Unset: the endpoint answers 404. Mount the directory, not the single files, so that replaced files appear. A link that leaves the directory is refused. See [The certificate of the direct link](#the-certificate-of-the-direct-link) |
| `DEVICE_CA_DIR` | no | `/device-ca` | the CA of the mower certificates: its key, its certificate and the revocation list. The app makes the files, the folder must exist. Unset: the app signs nothing. See [Certificates by one-time code](#certificates-by-one-time-code) |
| `NTRIP_HOST`, `NTRIP_MOUNTPOINT`, `NTRIP_USER`, `NTRIP_PASSWORD` | no | (secret, server-side `.env`) | the caster the server tells the mowers to use; all four or none. The password is never logged or returned. `NTRIP_PORT` defaults to `2101`. See [Mower commands](#mower-commands) |

**Database:** TimescaleDB on Postgres 17 (`timescale/timescaledb:2.30.2-pg17`
or newer 2.x). The first migration runs `CREATE EXTENSION IF NOT EXISTS
timescaledb`, so the database user must own the database and either be a
superuser (the image's `POSTGRES_USER` is) or the extension must already exist.

**Routes the app serves itself.** The app has its own host, `https://app.rmx.lt/`,
and its routes start at the root: Caddy proxies every path of that host as-is,
with no prefix to add or strip. The app does its own login, so Caddy
needs no `basic_auth` in front of it:

| Path | Login | What |
|---|---|---|
| `/` and every path not listed below | public | the client (static files, `index.html` fallback); it shows the login form |
| `/api/auth/login`, `/api/auth/logout` | public | login, logout |
| `/api/mower-codes`, `/api/mower-codes/collect` | public | a mower without certificates asks for a code and collects |
| `/api/firmware/upload`, `/api/firmware/update`, `/api/firmware/update/{mower}` | upload token | a script uploads a firmware version and updates a mower |
| `/health` | public | `{"status":"ok","db":true,"mqtt":true,"version":"0.1.0"}`, 200 or 503 |
| `/api/auth/me`, `/api/auth/logout-all`, `/api/maps…`, `/api/settings…` | session | REST |
| `/api/devices…`, `/api/firmware…`, `/api/ntrip`, `/api/mower-codes/lookup`, `/api/mower-codes/approve` | session | REST |
| other `/api/…` | public | 404 |
| `/ws` | session | WebSocket (Caddy proxies upgrades by default) |

**Proxy requirements:** pass on `Host`, `Origin` and `Cookie` unchanged (Caddy
does by default) and set `X-Forwarded-For` (Caddy does; the rate limits
use it). **First user:** see [Users](#users).

**MQTT devices** connect to the broker's public TLS listener (VPS:
`mqtts://mqtt.rmx.lt:8883`, `use_username_as_clientid`), so a device's client
id is its login. Its ACL needs: its own `mower/<login>/#` (covered by the broker's
`pattern readwrite mower/%u/#`) plus read
`mower/status/server`. The broker needs no WebSocket listener and Caddy no MQTT
route: browsers don't use MQTT. An old `MQTT_WS_URL` in the
environment is ignored.

**Deploy job:** every push to `production` deploys automatically (`feat/…` → PR → `development` → PR → `production`), except one that only changes `wiki/`. After pushing the image,
`deploy.yml` connects over SSH as the VPS user `deploy`
and sends only the tag `sha-<short>`. That user's key is restricted to one
forced command, the deploy script in `rmx-server-infra` (it moves from the old
probe stack to `services/app/` in
[rmx-server-infra#85](https://github.com/rmx-lt/rmx-server-infra/issues/85)).
It checks the tag, pulls the image, restarts `app`, waits until the container
is healthy (the image's `healthcheck`, `GET /health`), and rolls back to the previous tag if the new one isn't
healthy (the job then fails).

Repository secrets: `DEPLOY_HOST`, `DEPLOY_SSH_KEY` (the private key),
`DEPLOY_KNOWN_HOSTS` (the VPS's ed25519 host-key line, pinned). Rotating the
key is described on the wiki page [Server-Infra](Server-Infra) (§10).

## License

[Apache-2.0](https://github.com/rmx-lt/rmx-server-app/blob/development/LICENSE).
