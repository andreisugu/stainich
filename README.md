# Stainich

Stainich is a self-hosted photo and video library in a single static Go binary.
The name is Old High German *stain*, "stone", with the *-ich* suffix: "strong as
stone", following the same naming shape as Immich. It implements the Immich
v4.0.1 HTTP API, so the official Immich mobile app can use it as its server,
while originals stay on a WebDAV host and metadata stays in a local SQLite
database. No Postgres, no Redis, no ML container, no ffmpeg.

> **Status: early release.** `v0.4.1` is tagged and published with multi-arch
> binaries (`linux`, `darwin`, `freebsd` and `windows`, including Raspberry Pi
> ARMv6, ARMv7 and ARM64, each target with `SHA256SUMS.txt`) and multi-arch
> Docker images at `ghcr.io/andreisugu/stainich`. The tree builds, vets and
> tests clean and the API is pinned by a conformance test, but it has not been
> run at scale by anyone else, and no upgrade or migration path is promised
> between releases yet. Treat it as early software to evaluate, not to trust
> with the only copy of your library.

## What it is

- A single process that owns the HTTP API, the thumbnail pipeline and the
  scanner. The only runtime dependency is a WebDAV host you already run.
- An Immich-compatible front door: login, API keys, timeline, albums, people,
  shared links, search, trash, upload and the v2 sync stream.
- A frugal server: one binary of 14.33 MiB stripped on `linux/amd64` (15.04 MiB
  with the opt-in video-thumbnail decoder; 14.00 MiB on `linux/arm64` with
  `vthumb`), a self-imposed memory ceiling, and SQLite in WAL mode as the only
  database.

## Features

**API surface.** 299 `/api` route patterns (300 non-root patterns including
discovery), targeting the Immich v4.0.1 mobile contract with `featureLevel: 4`.
The historical v3.4.2 ledger in `docs/api-parity.md` records 262 of 287 operations;
the v4 additions are listed there:
server info and version endpoints, password login, bearer/API-key/cookie auth,
sessions, API keys, users and admin user management, asset upload with SHA-1
deduplication, bulk-upload check, asset get/update/delete, trash and restore,
device assets, statistics, timeline buckets and pages, album CRUD and
membership, people, memories ("on this day"), map markers, cities and places,
metadata search, shared links with public access, libraries, and the v2 sync
stream (including face records) with persisted checkpoints. A small
`/api/stainich/*` group adds scan status/trigger, stats and backup.

**Media delivery.** Originals and pre-encoded videos are served either through
a zero-buffer proxy or as short-lived signed `302` redirects to a host of your
choosing. Both are first class; the mode is chosen in config and can be
overridden per request.

**Thumbnails.** `250px` and `1440px` JPEGs are rendered lazily in pure Go from
the original, cached under `data_dir`, and bounded by a soft size limit. A
`-tags vthumb` build also extracts a first-keyframe H.264 video thumbnail,
rotated to the track's matrix; untagged builds, and footage in a codec that
decoder cannot read, serve a memoized placeholder card instead.

**Metadata.** EXIF and ThumbHash are extracted in pure Go at scan and upload
time, so no external image tooling is needed.

**Import.** `stainich import-immich` reads a plain Immich `pg_dump` or a
`pg_dumpall` cluster dump (importing only the Immich database section), maps
Immich's library paths onto your WebDAV prefixes, and keeps existing bcrypt
password hashes usable.

**Storage rules.** Libraries are declared with prefixes; the most specific one
wins, and `read_only: true` refuses every write below that prefix with a `403`.

**Web UI.** A small embedded single-page UI is served at `/`, with no build step
and no external assets. It ships a PWA manifest and icon (installable as a
standalone app) and follows the OS light/dark preference with an explicit
System / Light / Dark toggle and visible keyboard focus.

**Live events.** `/api/socket.io/` speaks Engine.IO v4 over long-polling, so the
app and the Web UI learn about an upload, trash, restore, metadata edit or
permanent delete from another session instead of polling for it. The hub behind
it is bounded — 64 sessions, 16 queued events each with drop-oldest, a 60-second
reap — and a server with no client connected pays one mutex acquire per write and
encodes nothing. Shutdown closes the hub before draining connections, so a
`SIGTERM` never waits out an open poll.

**Mail (optional).** With an `smtp` block in `config.yml`, an admin can send a
test message from `POST /api/admin/notifications/test-email`; without one the
route answers `400` and `/api/server/features` reports `email: false`. The mailer
is `net/smtp` plus `crypto/tls` — STARTTLS, implicit TLS on 465, plain relay,
AUTH PLAIN — and refuses a recipient, sender or subject carrying a line break
rather than escaping it.

**Runtime settings.** Six admin settings can be changed over the API and survive
a restart: the login banner, public usernames, custom CSS, the trash window and
its switch, and the face threshold. They are stored in the database, cached in
process, and overlaid on `/system-config`, `/config`, `/public/config`,
`/server/config` and `/server/theme`. Everything else in that document stays a
file: a `PUT` that would change a file-managed key is refused by name, while the
full `SystemConfigDto` the admin page submits is accepted as long as only those
six differ from what it just read.

**Integrity reports.** `POST /api/admin/integrity/report` walks the library one
directory at a time and compares it against the database, reporting files that
are missing on storage and files no row names. It streams rather than collecting
paths — one storage listing and one index range per directory — keeps exact
counts while storing at most 50,000 findings, writes the report under
`data_dir/integrity/`, and keeps the newest five. `GET /summary`, the report
list, the stored JSON and per-type CSV exports read what that walk wrote.

## Limits, stated plainly

- **No models in the server process.** The server computes no embeddings and
  reads no text off images: face detection, CLIP embeddings and OCR are jobs
  drained by an offloaded worker (see `docs/search.md` and
  `tools/worker/README.md`). `/api/server/features` reports `facialRecognition`,
  `smartSearch` and `ocr` as available because a worker can produce the data
  they promise; with nothing draining the queue those screens stay empty and
  smart search falls back to metadata. Faces are clustered into people here
  (`internal/store/recognition.go`), OCR text is folded into the full-text row,
  and `importFaces` stays false because face data is not pulled out of an
  Immich instance. Upload deduplication is exact and checksum-based: the same
  bytes are never stored or transferred twice, and `duplicateDetection` is
  advertised so the app checks before sending a re-backup. `/api/duplicates`
  also lists perceptual near-duplicates — copies that were resized, recompressed
  or re-shared and so share no checksum. Two screens find them: a 64-bit
  difference hash compared with multi-index hashing (52 µs and no allocation per
  thumbnail, so it runs on upload), and a cosine scan inside one CLIP k-means
  bucket at a time, which keeps the cost at a few hundred vectors in RAM instead
  of the whole index. Groups are stored, so the list is a small table read rather
  than a library scan per request, and a group the user kept stays dismissed.
  `stainich find-duplicates` backfills the hashes from cached thumbnails.
- **Password and passkey login.** Passkeys arrived at feature level 2
  (`ServerFeatureLevel.Passkeys` in Immich's terms), and all eight `passkeys`
  operations answer: registration, authentication, list, read, rename and delete.
  The server now advertises feature level 4 (`Passkeys`, `SyncPendingReset` and
  `AlbumPinning`), matching the v4.0.1 API target.
  The verifier is stdlib only — a bomb-safe CBOR decoder, COSE key parsing and
  ES256/RS256/EdDSA signature checks — with the challenge kept in a bounded
  in-memory store (256 entries, two minutes) rather than a table. Registration
  binds a credential to the host name the server is served on, so a passkey
  registered at one address does not work at another; the two unauthenticated
  ceremony routes share the password login rate limiter, and an unknown email
  answers an empty credential list, exactly as an account with no passkeys does.
  A regression test fails the build if the advertised level and the registered
  passkey routes ever disagree.
- **Optional single sign-on, stdlib only.** Setting `oauth.enabled` turns on the
  OpenID Connect authorization-code flow with PKCE against any provider:
  discovery, JWKS, RS256/ES256/ES384 ID-token verification and the UserInfo
  top-up, all from the standard library. The client secret lives in the 0600
  `secrets.yml`, and a public client that relies on PKCE alone needs none. With
  the block off — the default — the process builds no OIDC client at all, so the
  feature costs no memory and `/server/features` reports `oauth` false rather
  than offering a button it cannot honour. Linking is conservative: an identity
  is bound to an account by its `sub`, an existing account is matched by e-mail
  only when the provider marks the address verified, and creating one for an
  unknown identity needs `oauth.auto_register`. Unlinking refuses an account
  that would be left with no password, no passkey and no provider.
- **No transcoding.** There is no ffmpeg and no HLS. Videos play as stored; a
  separate pre-encoded tree (`encoded_video_prefix`) is served when present.
  Nothing is converted on demand. A build with `-tags vthumb` additionally
  renders video thumbnails from the first H.264 keyframe: one frame through the
  low-level decoder costs ~12 MB and ~25 ms, where the library's buffered reader
  measured 106-149 MB. Without the tag, and for HEVC/iPhone footage the H.264
  decoder cannot read, the drawn placeholder card is served instead.
- **Smart search needs a worker for recall, metadata for the fallback.**
  `/api/search/smart` ranks CLIP text embeddings against the image embeddings a
  `clip` job stored, scored through the quantised `clip_index` (`docs/search.md`).
  A query with no cached embedding enqueues a `clip-text` job and waits 900 ms
  for a worker; if no worker answers it falls back to the same structured
  metadata filters rather than failing.
- **Some routes are shape-compatible placeholders.** Server version history and
  a few asset extras answer with an empty list so the client keeps working.
  Partners, stacks, tags, notifications and the folder browser are backed by the
  database, and also stream over sync.
- **One process, one writer.** SQLite runs in WAL mode on a single connection;
  there is no horizontal scale-out and no external cache.
- **Two storage backends, one behaviour.** The media trees are served either
  from a WebDAV host (`webdav_base_url`) or from a local directory
  (`storage_path`) such as a USB or NFS mount on a small board. Set exactly one
  of the two keys; both or neither fails startup with a message naming them. A
  local deployment needs no `secrets_file`, and every route, scan and stream is
  the same code path on either backend.
- **Version pinning.** The server reports Immich 4.0.1 with `featureLevel: 4`.
  An app that targets a different API generation may call routes that do not
  exist here and get a `404`, or expect fields this server does not send.
- **Optional email, OAuth and runtime config.** SMTP (`smtp`) and OIDC (`oauth`)
  are optional, and `PUT /system-config` supports the six-key runtime settings
  allowlist described above. File-managed keys remain in `config.yml` and require
  a restart. XMP sidecars are read on upload and optionally written back when
  `sidecar_write_back: true`.
- **Reverse geocoding is offline and optional.** `stainich geodata-update` builds
  a SQLite gazetteer of city coordinates; with that file present, uploads, scans
  and `stainich geodata-backfill` name a geotagged asset, and
  `/api/server/features` reports `reverseGeocoding: true`. Without it the server
  makes no lookup at all and the map shows bare pins: nothing is downloaded at
  runtime beyond the explicit update, and no city list is held in memory (the
  index is read page by page, ~13 MiB on disk for the 200k-city dump).

## Requirements

- Go 1.25.0 or newer to build (the module declares `go 1.25.0`).
- Linux `amd64`, `arm64`, `armv7`, `armv6` or `riscv64`, macOS `arm64` or
  `amd64`, FreeBSD `amd64`, or Windows `amd64`. Every target builds with
  `CGO_ENABLED=0`; `make build` covers the host you are on and
  `.github/workflows/release.yml` publishes one archive per target.
- A WebDAV host with read/write access to the trees you configure, reachable
  over HTTP or HTTPS with Basic auth, or a local directory holding those trees
  (`storage_path`, no credentials needed).
- A writable data directory for `stainich.db`, thumbnails and avatars.

## Quick start

Three ways in, fastest first. All of them end at the same built-in setup
screen: open the web UI, create the first account, and that account becomes
the administrator.

### Docker Compose (60-second start)

```sh
cp .env.example .env
mkdir -p data photos
docker compose up -d
```

Open `http://localhost:2283` and create the first admin account through the
setup screen. The container runs as UID/GID 1000 (override with `PUID`/`PGID`
in `.env`); pre-create `data` and `photos` so they belong to you. The image is
`ghcr.io/andreisugu/stainich:latest` (`:latest-vthumb` adds the opt-in H.264
video-thumbnail decoder). Behind a reverse proxy, set `STAINICH_PUBLIC_URL` to
the public https origin and `STAINICH_TRUSTED_PROXIES` to the proxy's address
in `.env`.

### macOS / Linux binary (env-only, no config file)

```sh
mkdir -p data photos
STAINICH_STORAGE_PATH=./photos STAINICH_DATA_DIR=./data ./stainich serve
```

Open `http://127.0.0.1:2283` and create the first admin account. No `config.yml`
needed — the `STAINICH_*` environment variables below are a complete
configuration on their own.

### Windows binary (env-only, no config file)

```powershell
mkdir data, photos
$env:STAINICH_STORAGE_PATH = ".\photos"
$env:STAINICH_DATA_DIR = ".\data"
.\stainich.exe serve
```

### Manual systemd install (config file)

The example config is the reference for every key; this walks the minimum.

1. **Build and install.**

   ```sh
   make build
   sudo install -m 0755 stainich /usr/local/bin/stainich
   sudo install -d -m 0755 /etc/stainich /var/lib/stainich
   sudo install -m 0644 config.example.yml /etc/stainich/config.yml
   ```

2. **Edit `/etc/stainich/config.yml`.** At minimum set `public_url` and the real
   `webdav_base_url`, and check that `data_dir` is writable by the service user
   while `secrets_file` is readable by it. Leave `listen_addr` on loopback
   unless a reverse proxy fronts it. The configured prefixes must already exist
   on the WebDAV host and be writable for uploads.

3. **Create the secrets file.** It holds the WebDAV credentials and is read
   automatically through `secrets_file` in the config.

   ```sh
   sudo install -m 0600 /dev/null /etc/stainich/secrets.yml
   sudoedit /etc/stainich/secrets.yml
   ```

   ```yaml
   webdav_user: "stainich"
   webdav_pass: "replace-me"
   ```

   There is no separate config-validate subcommand; an unreadable or malformed
   file fails `serve` and the other commands at startup, with the path named.

4. **Create the first administrator.** This writes to SQLite, so run it once
   before the service starts. The password lands in shell history; use a
   throwaway shell if that matters to you.

   ```sh
   sudo stainich user add --config /etc/stainich/config.yml \
     --email you@example.com --name "You" --password 'a-long-password' --admin
   ```

5. **Run it.**

   ```sh
   sudo stainich serve --config /etc/stainich/config.yml
   ```

   Open `http://127.0.0.1:2283/` for the web UI, or put your TLS proxy in front
   and use `public_url`. The first periodic scan runs after `scan_interval_min`
   minutes; trigger one immediately with `POST /api/stainich/scan` from an
   authenticated session. Run `stainich scan` only while `serve` is stopped,
   never alongside it.

## CLI

```
stainich serve          --config /etc/stainich/config.yml [--secrets /etc/stainich/secrets.yml]
stainich scan           --config ... [--secrets ...] [--force]
stainich import-immich  --config ... --file dump.sql.gz [--database immich] [--dry-run]
stainich user add       --config ... --email ... --name ... --password ... [--admin]
stainich user passwd    --config ... --email ... --password ...
stainich user list      --config ...
stainich apikey add     --config ... --email ... --name ...
stainich backup         --config ... [--out /path/or/webdav/path]
stainich migrate        --config ...
stainich geodata-update [--config ... | --data-dir ...] [--dataset cities500|cities5000]
stainich geodata-backfill --config ... [--batch N] [--limit N] [--dry-run]
stainich find-duplicates [--config ... | --data-dir ...] [--hamming 6] [--clip-cosine 0.97] [--hash-cache]
stainich restore        [--config ... | --data-dir ...] [--file backup[.gz]]
stainich apply-staged-restore [--data-dir ... | --config ...]
stainich healthcheck    [--url http://127.0.0.1:2283/health]
stainich version
```

- `serve` runs the HTTP server, the scanner loop and graceful shutdown.
- `scan` walks the configured libraries once and prints a JSON summary.
  `--force` re-reads files that look unchanged.
- `import-immich` accepts a plain dump or a cluster dump, gzipped or not, or
  `-` for stdin. `--dry-run` parses and counts without writing.
- `user` and `apikey` manage accounts without HTTP; useful for bootstrap and
  recovery.
- `backup` takes a consistent SQLite snapshot (`VACUUM INTO`), gzips it, and
  writes it locally or uploads it to the WebDAV backup path.
- `migrate` opens the database, applies the schema statements and exits. Use it
  to check a config and a data directory before starting the service.
- `geodata-update` downloads the public GeoNames dump and builds
  `<data_dir>/geodata.db`, the offline reverse geocoder. `--dataset cities5000`
  trades village coverage for half the file. The build writes to a temporary
  file and renames it into place, so a running server keeps answering from the
  old dataset until the swap. `serve` and `scan` use the file when it exists and
  skip reverse geocoding when it does not; there is nothing to enable in
  `config.yml`.
- `geodata-backfill` names the geotagged assets that have no city yet: it walks
  `asset_exif` in chunks, resolves each coordinate and writes `city`/`state`/
  `country` back, which the `asset_city_counts` triggers fold into the place
  browser immediately. Interrupting it is safe; the rows already written stay
  written. `--dry-run` reports the counts without writing.
- `find-duplicates` runs perceptual near-duplicate detection over a library that
  already exists: it hashes the 250px thumbnails the cache holds (never the
  originals, so a big library costs no WebDAV reads), then groups the pictures
  whose 64-bit difference hashes are within `--hamming` bits and the ones whose
  CLIP embeddings in the same k-means bucket score at least `--clip-cosine`. The
  groups are what `GET /api/duplicates` lists afterwards. `--hash-cache=false`
  skips the hashing pass, and a picture with no cached thumbnail stays unhashed
  until something renders it. Interrupting it is safe; the hashes already stored
  are kept.
- `restore` swaps a backup into place with the service stopped: it verifies the
  file, keeps the outgoing database as `restore-backup-<time>.db`, clears
  maintenance mode in the restored copy and exits. Without `--file` it takes the
  newest dump in `<data_dir>/backups`; gzipped dumps are accepted.
- `apply-staged-restore` is what the unit runs before `ExecStart`. It applies
  `restore-pending.json`, which `POST /api/admin/database-restore` writes, and
  exits non-zero if anything is wrong so the service never starts on a
  half-applied database. With no marker armed it does nothing.
- `healthcheck` GETs `--url` (default `$STAINICH_HEALTHCHECK_URL` or
  `http://127.0.0.1:2283/health`) with a 3-second timeout and exits `0` only on
  HTTP 200. A scratch or alpine image needs neither `curl` nor `wget` for its
  `HEALTHCHECK`.

## Configuration: `STAINICH_*` environment variables

Every key in `config.yml` can also be set — and overridden — through a
`STAINICH_*` environment variable, so a container or a one-off boot needs no
config file at all. When no config file exists and `STAINICH_STORAGE_PATH` or
`STAINICH_WEBDAV_BASE_URL` is set, the built-in defaults plus the environment
are a complete configuration. The environment wins over both `config.yml` and
`secrets.yml`.

| Variable | Config key | Notes |
| --- | --- | --- |
| `STAINICH_LISTEN_ADDR` | `listen_addr` | Default `127.0.0.1:2283` |
| `STAINICH_PUBLIC_URL` | `public_url` | Falls back to `http://<listen_addr>` |
| `STAINICH_DATA_DIR` | `data_dir` | SQLite, thumbnails, avatars |
| `STAINICH_STORAGE_PATH` | `storage_path` | Local-directory backend |
| `STAINICH_WEBDAV_BASE_URL` | `webdav_base_url` | WebDAV backend |
| `STAINICH_WEBDAV_USER` | `webdav_user` | |
| `STAINICH_WEBDAV_PASS` | `webdav_pass` | Secret; accepts `_FILE` |
| `STAINICH_TRUSTED_PROXIES` | `trusted_proxies` | Comma-separated |
| `STAINICH_ALLOWED_ORIGINS` | `allowed_origins` | Comma-separated |
| `STAINICH_SCAN_INTERVAL_MIN` | `scan_interval_min` | Integer |
| `STAINICH_METRICS_ENABLED` | `metrics_enabled` | Boolean; see metrics below |
| `STAINICH_SIDECAR_WRITE_BACK` | `sidecar_write_back` | Boolean |
| `STAINICH_OAUTH_ENABLED` | `oauth.enabled` | Boolean |
| `STAINICH_OAUTH_ISSUER_URL` | `oauth.issuer_url` | |
| `STAINICH_OAUTH_CLIENT_ID` | `oauth.client_id` | |
| `STAINICH_OAUTH_CLIENT_SECRET` | `oauth.client_secret` | Secret; accepts `_FILE` |
| `STAINICH_OAUTH_SCOPE` | `oauth.scope` | |
| `STAINICH_OAUTH_BUTTON_TEXT` | `oauth.button_text` | |
| `STAINICH_OAUTH_AUTO_REGISTER` | `oauth.auto_register` | Boolean |
| `STAINICH_OAUTH_AUTO_LAUNCH` | `oauth.auto_launch` | Boolean |
| `STAINICH_SMTP_ENABLED` | `smtp.enabled` | Boolean |
| `STAINICH_SMTP_HOST` | `smtp.host` | |
| `STAINICH_SMTP_PORT` | `smtp.port` | Integer |
| `STAINICH_SMTP_FROM` | `smtp.from` | |
| `STAINICH_SMTP_USER` | `smtp.username` | |
| `STAINICH_SMTP_PASS` | `smtp.password` | Secret; accepts `_FILE` |
| `STAINICH_SMTP_IGNORE_CERT` | `smtp.ignore_cert` | Boolean |

**Docker Secrets.** Every secret variable also accepts a `*_FILE` companion —
`STAINICH_WEBDAV_PASS_FILE`, `STAINICH_OAUTH_CLIENT_SECRET_FILE`,
`STAINICH_SMTP_PASS_FILE` — that reads the value from that file with trailing
CR/LF trimmed, the way Docker secrets are mounted. Setting both the variable
and its `_FILE` companion is a startup error; so is an unreadable file. Neither
error message ever contains the secret value.

Booleans accept `1/true/yes/on` and `0/false/no/off`, case-insensitive; any
other value — including an empty one — is a startup error naming the variable.

## Observability

**`GET /health` and `GET /healthz`.** Unauthenticated probes that answer `200`
with `{"status":"ok","db":"ok","version":"..."}` while the database responds,
and `503` with `"degraded"` the moment it does not. They stay reachable during
maintenance mode — that is exactly when a probe matters — so a load balancer or
tunnel stops routing to a half-dead process.

**`GET /metrics`.** A zero-dependency Prometheus scrape in the text exposition
format (stdlib only; `go.mod` never grows). Access is safe by default: an
authenticated **admin** always passes; anyone else needs both
`metrics_enabled: true` (or `STAINICH_METRICS_ENABLED=true`) **and** a direct
loopback scrape with no forwarding headers — which is what keeps a public
tunnel out, since cloudflared and every reverse proxy set `X-Forwarded-For` or
`CF-Connecting-IP`. Everything else gets the same `404` an unknown path gets.
The scrape exports `stainich_up`, `stainich_info`, `stainich_users_total`,
`stainich_assets_total`, `stainich_db_size_bytes`, `stainich_jobs`,
`stainich_http_requests_*`, and the Go runtime's `go_goroutines` and
`go_memstats_*`.

**Embedded PWA and themes.** The web UI ships a `manifest.webmanifest` and an
`icon.svg`, so a browser can install Stainich as a standalone PWA. The
interface follows the operating system's light/dark preference and offers an
explicit System / Light / Dark toggle, with visible keyboard focus throughout.

## Pointing the official Immich app at it

1. Install the official Immich mobile app at a version that targets API 4.0.1
   (or a later compatible app).
2. Enter your `public_url` (for example `https://photos.example.com`) as the
   server address. Do not append `/api`.
3. Log in with the email and password created by `stainich user add`.
4. The app reads `/api/server/features`: faces, smart search and OCR are
   reported as available, but they only produce data once a worker is draining
   the job queue - with none, the people screen stays empty and smart search
   falls back to metadata. Sidecars are parsed on upload, with or without a
   worker. Duplicate detection is on, so the app runs its pre-upload check and
   a re-backup only sends checksums for files the server already has. The core
   flow - timeline, albums, upload and backup, trash, shared links - is served
   by the routes listed above.

The legacy wire contract is pinned by `TestImmichV342MobileConformance`, and the
v4.0.1 additions are pinned by the `TestV4*` tests. They drive a real HTTP
server, a real SQLite file and an in-memory WebDAV server rather than calling
handlers directly. Those tests are not a substitute for trying your app version
against your deployment.

## Deployment notes

**One binary, no sidecars.** `CGO_ENABLED=0 go build` produces a static binary.
The optional video-thumbnail decoder is opt-in: `go build -tags vthumb` adds
about 0.71 MiB (741,376 bytes measured) and the `gen2brain/h264` + `demux`
modules. It carries an H.264 patent caveat, which is why it is not in the
default build; run `go mod tidy` with `GOFLAGS=-tags=vthumb` or the modules are
pruned again. The Makefile adds `-trimpath -ldflags="-s -w"`. On Go 1.25.5,
with those flags, the current tree measures 15,028,408 bytes untagged
(`linux/amd64`, 14.33 MiB), 15,765,688 bytes with `-tags vthumb` (`linux/amd64`,
15.04 MiB), and 14,680,248 bytes with `-tags vthumb` (`linux/arm64`, 14.00 MiB).
All three are below the 16 MiB design budget in `ARCHITECTURE.md`; the
measurement builds left `go.mod` and `go.sum` unchanged.

**Multi-arch releases.** Pushing a `v*` tag runs
`.github/workflows/release.yml`, which tests and then packages every target as
`stainich-<version>-<os>-<arch>.tar.gz` (`.zip` on Windows) holding the binary,
`README.md`, `LICENSE` and `config.example.yml`, and publishes them with
`SHA256SUMS.txt`: `linux` `amd64`/`arm64`/`armv7`/`armv6`/`riscv64`, `darwin`
`arm64`/`amd64`, `freebsd` `amd64` and `windows` `amd64`, each with a `-vthumb`
variant. On a Raspberry Pi, choose `linux-armv6` for a Pi Zero or Pi 1,
`linux-armv7` for a 32-bit Pi 2/3/4, and `linux-arm64` for a 64-bit Pi OS.
Running the workflow manually builds the same matrix as workflow artifacts
without publishing anything. One behavioural difference across targets:
`/api/server/storage` reports real filesystem figures on Unix and zeros on
Windows, which has no comparable `statfs`.

**Memory.** The process sets `GOGC=50` and a 96 MiB soft Go memory limit at
startup, so it does not need `GOMEMLIMIT` in the environment. With an empty
database and scanning disabled, RSS measured about 11 MiB on an arm64 host;
expect more once thumbnails, uploads and sync streams are in flight. The design
budget in `ARCHITECTURE.md` is 20-35 MiB idle, and a systemd cap of 128 MiB.

A minimal unit:

```ini
[Unit]
Description=Stainich photo server
After=network-online.target
Wants=network-online.target

[Service]
User=stainich
Group=stainich
# Applies a staged restore before the database is opened; a no-op otherwise.
ExecStartPre=/usr/local/bin/stainich apply-staged-restore --config /etc/stainich/config.yml
ExecStart=/usr/local/bin/stainich serve --config /etc/stainich/config.yml
Restart=on-failure
RestartSec=3
MemoryHigh=96M
MemoryMax=128M
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/stainich

[Install]
WantedBy=multi-user.target
```

`/etc/stainich` stays readable but not writable under `ProtectSystem=strict`,
which is what the config and secrets need. The service user must own
`data_dir`.

**TLS and exposure.** Stainich does not terminate TLS and binds loopback by
default. Put it behind a reverse proxy that terminates TLS, forwards to
`127.0.0.1:2283`, and sets an upload body limit at least as large as your
biggest video. `public_url` must be the origin clients actually use, because
URLs handed to the app are built from it.

If that proxy is the only thing in front of Stainich, list it in
`trusted_proxies`. `X-Forwarded-For` is ignored from any other peer, because
anyone can send it: without that list a remote caller could claim a LAN address
and be handed the split-horizon stream URL. The chain is read right-to-left,
skipping proxies you listed, so a visitor-chosen prefix cannot win. The same
list gates `CF-Connecting-IP`, the single-hop value a tunnel sets, and
`X-Forwarded-Proto: https`, which is what makes auth cookies `Secure` behind a
TLS-terminating proxy.

A browser origin other than `public_url` needs `allowed_origins`. Credentialed
CORS is limited to same-origin requests, the origin of `public_url` and the
entries listed there; an unlisted `Origin` gets neither CORS header, rather than
the reflected origin older builds echoed.

**SQLite.** WAL mode, one pooled connection, explicit `rows.Close()` before
nested queries. Do not point a second process at the same database file. Back up
with `stainich backup`, not by copying the file under a running server; the
snapshot path is the supported one. To restore, stop the service and run
`stainich restore --config /etc/stainich/config.yml`; it verifies the dump, keeps
the database it replaces as `restore-backup-<time>.db`, clears maintenance mode
in the restored copy and removes stale `-wal`/`-shm` files itself. A plain byte
copy is not equivalent: the schema of a WAL database can live in the log, so a
copy without it can be missing whole tables.

**Thumbnails.** The cache is disposable: deleting `data_dir/thumbs` costs CPU to
regenerate and nothing else. `thumb_cache_max_gb` is a soft limit, not an
eviction policy.

**Read-only libraries.** Mark imported or archival trees `read_only: true`.
Every write path - upload, update, delete, trash purge - goes through one guard
and answers `403` naming the library.

## Signed redirects

Serving bytes from a separate host is optional. The contract - HMAC-SHA256 over
the sign path, the percent-encoded relative path and an expiry, plus what a
verifier must reject - is in [`docs/signed-urls.md`](docs/signed-urls.md). With
`stream_base_url` empty, Stainich proxies every byte itself. `?proxy=1` and
`?proxy=0` override the configured mode per request. `contrib/router-lighttpd/`
holds one reference verifier; nothing in Stainich depends on it.

## Documentation map

| File | Contents |
| --- | --- |
| `ARCHITECTURE.md` | Design, resource budgets, API compatibility details, importer mapping |
| `config.example.yml` | Every configuration key with its default and a comment |
| `docs/signed-urls.md` | Signed-URL message format, worked example, verifier checklist |
| `docs/migration-neutral-defaults.md` | Neutral path defaults and how to pin the old ones |
| `docs/immich-v3.4.2-ref/` | Vendored Immich 3.4.2 DTOs and controllers used as the API reference |
| `docs/release-todo.md` | Deferred work and recorded decisions before a public release |
| `docs/api-parity.md` | Measured Immich API parity: what the mobile app cannot do yet |
| `docs/format-parity.md` | File formats and extensions: what Immich handles, what we store, what we can thumbnail |
| `CONTRIBUTING.md` | Build, test, gate commands, identifier rule, commit style |
| `SECURITY.md` | Private vulnerability reporting and hardening checklist |
| `contrib/router-lighttpd/` | Optional lighttpd verifier for signed URLs |

## Contributing and security

Contributions are accepted under AGPL-3.0. Read `CONTRIBUTING.md` before
opening a pull request: the gate commands and the release guard are not
optional. Report vulnerabilities privately as described in `SECURITY.md`, not in
a public issue.

## Community

Setup questions, bug reports, and feature requests are welcome on Discord:
**[discord.gg/hMpK3QpXKn](https://discord.gg/hMpK3QpXKn)**

## Licence

Stainich is licensed under the GNU Affero General Public License v3.0
(AGPL-3.0); the full text is in [`LICENSE`](LICENSE). The AGPL treats network
use as distribution, so if you run a modified version as a hosted service you
must offer the corresponding source to the people using that service.
