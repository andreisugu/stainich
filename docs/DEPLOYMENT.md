# Deployment guide

Stainich runs as **one static binary with no sidecars**: no Postgres, no Redis,
no ML service, no `ffmpeg` subprocess, no CGO. This guide covers the shapes a
deployment takes — systemd, Docker, reverse proxy, backups and storage.

## Requirements

- Linux `amd64`, `arm64`, `armv7`, `armv6` or `riscv64`, macOS `arm64` or
  `amd64`, FreeBSD `amd64`, or Windows `amd64`. Every target builds with
  `CGO_ENABLED=0`.
- A storage backend: a WebDAV host with read/write access to the trees you
  configure (HTTP or HTTPS with Basic auth), **or** a local directory holding
  those trees (`storage_path`, no credentials needed — a USB or NFS mount on a
  small board works).
- A writable data directory for `stainich.db`, thumbnails and avatars.
- Go 1.25.0 or newer only if you build from source.

## Binary sizes and builds

`CGO_ENABLED=0 go build` produces a static binary. The optional video-thumbnail
decoder is opt-in: `go build -tags vthumb` adds about 0.71 MiB (741,376 bytes
measured) and the `gen2brain/h264` + `demux` modules. It carries an H.264 patent
caveat, which is why it is not in the default build; run `go mod tidy` with
`GOFLAGS=-tags=vthumb` or the modules are pruned again. The Makefile adds
`-trimpath -ldflags="-s -w"`.

On Go 1.25.5, with those flags, the current tree measures 15,028,408 bytes
untagged (`linux/amd64`, 14.33 MiB), 15,765,688 bytes with `-tags vthumb`
(`linux/amd64`, 15.04 MiB), and 14,680,248 bytes with `-tags vthumb`
(`linux/arm64`, 14.00 MiB). All three are below the 16 MiB design budget in
`ARCHITECTURE.md`.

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
budget in `ARCHITECTURE.md` is 20-35 MiB idle.

## Docker Compose

```sh
cp .env.example .env
mkdir -p data photos
docker compose up -d
```

Open `http://localhost:2283` and create the first admin account through the
setup screen. The image is `ghcr.io/andreisugu/stainich:latest`
(`:latest-vthumb` adds the opt-in H.264 video-thumbnail decoder; versioned tags
`vX.Y.Z` and `vX.Y.Z-vthumb` are also published). The container runs as
UID/GID 1000 (override with `PUID`/`PGID` in `.env`), is `read_only` with a
tmpfs `/tmp` and `no-new-privileges`, and publishes `${STAINICH_PORT:-2283}`.
Pre-create `data` and `photos` so they belong to you. Behind a reverse proxy,
set `STAINICH_PUBLIC_URL` to the public https origin and
`STAINICH_TRUSTED_PROXIES` to the proxy's address in `.env`.

## systemd unit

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
`data_dir`. Install with:

```sh
make build
sudo install -m 0755 stainich /usr/local/bin/stainich
sudo install -d -m 0755 /etc/stainich /var/lib/stainich
sudo install -m 0644 config.example.yml /etc/stainich/config.yml
sudo install -m 0600 /dev/null /etc/stainich/secrets.yml
```

Then edit `/etc/stainich/config.yml` (at minimum `public_url` and the real
`webdav_base_url` or `storage_path`), put the WebDAV credentials in
`/etc/stainich/secrets.yml`, and create the first administrator once, before
the service starts (it writes to SQLite):

```sh
sudo stainich user add --config /etc/stainich/config.yml \
  --email you@example.com --name "You" --password 'a-long-password' --admin
```

The password lands in shell history; use a throwaway shell if that matters to
you. The first periodic scan runs after `scan_interval_min` minutes; trigger
one immediately with `POST /api/stainich/scan` from an authenticated session.

## TLS and reverse proxy

Stainich does not terminate TLS and binds loopback by default. Put it behind a
reverse proxy that terminates TLS, forwards to `127.0.0.1:2283`, and sets an
upload body limit at least as large as your biggest video. `public_url` must be
the origin clients actually use, because URLs handed to the app are built from
it.

If that proxy is the only thing in front of Stainich, list it in
`trusted_proxies`. `X-Forwarded-For` is ignored from any other peer, because
anyone can send it: without that list a remote caller could claim a LAN address
and be handed the split-horizon stream URL. The chain is read right-to-left,
skipping proxies you listed, so a visitor-chosen prefix cannot win. The same
list gates `CF-Connecting-IP`, the single-hop value a tunnel sets, and
`X-Forwarded-Proto: https`, which is what makes auth cookies `Secure` behind a
TLS-terminating proxy. List only the proxy itself, never a whole private range:
every address in it could then set the header.

A browser origin other than `public_url` needs `allowed_origins`. Credentialed
CORS is limited to same-origin requests, the origin of `public_url` and the
entries listed there; an unlisted `Origin` gets neither CORS header, rather than
the reflected origin older builds echoed. The bundled UI and the mobile app need
no entry.

## Signed redirects

Serving bytes from a separate host is optional. With `stream_base_url` empty,
Stainich proxies every byte itself; with it set, media answers as short-lived
signed `302` redirects to a host of your choosing. `?proxy=1` and `?proxy=0`
override the configured mode per request, and `default_stream_mode` chooses
between `auto` (redirect when a signing host is configured, otherwise proxy),
`redirect` and `proxy`.

The contract — HMAC-SHA256 over the sign path, the percent-encoded relative
path and an expiry, plus what a verifier must reject — is in
[`docs/signed-urls.md`](signed-urls.md). Keys: `stream_base_url`,
`lan_stream_base_url` (the split-horizon variant handed to trusted-LAN
clients), `stream_secret_file`, `stream_sign_path` (default `/stream/`),
`stream_ttl_seconds` (default 21600, 6 hours). `contrib/router-lighttpd/`
holds one reference verifier; nothing in Stainich depends on it.

## SQLite backup and restore

SQLite runs in WAL mode on a single pooled connection. **Do not point a second
process at the same database file**, and do not back up by copying the file
under a running server: the schema of a WAL database can live in the log, so a
copy without it can be missing whole tables.

- **Back up** with `stainich backup` — a consistent snapshot (`VACUUM INTO`),
  gzipped, written locally or uploaded to `backup_nas_path`. This is the
  supported path.
- **Restore** with the service stopped: `stainich restore --config
  /etc/stainich/config.yml` (optionally `--file`). It verifies the dump, keeps
  the database it replaces as `restore-backup-<time>.db`, clears maintenance
  mode in the restored copy and removes stale `-wal`/`-shm` files itself.
- **Staged restore from the API**: `POST /api/admin/database-restore` writes
  `restore-pending.json`; the unit's `ExecStartPre` runs
  `stainich apply-staged-restore`, which applies it and exits non-zero on any
  problem so the service never starts on a half-applied database.

## Storage backends

The media trees are served either from a WebDAV host (`webdav_base_url`) or
from a local directory (`storage_path`). **Set exactly one of the two keys;
both or neither fails startup with a message naming them.** A local deployment
needs no `secrets_file`, and every route, scan and stream is the same code path
on either backend — reading and writing are plain filesystem calls locally, so
a scan or a video thumbnail costs no HTTP request at all.

- **Libraries** are declared with prefixes; the most specific one wins, and
  `read_only: true` refuses every write below that prefix with a `403` naming
  the library. Mark imported or archival trees read-only. Every write path —
  upload, update, delete, trash purge — goes through one guard.
- **Uploads** land under `upload_prefix` (default `immich/library`), organised
  by owner, year and date. Pre-encoded videos are served from
  `encoded_video_prefix` when present — Stainich never transcodes.
- **Thumbnails** (`250px` and `1440px` JPEGs) are rendered lazily in pure Go
  from the original, cached under `data_dir`, and bounded by the soft
  `thumb_cache_max_gb` limit — a soft limit, not an eviction policy. The cache
  is disposable: deleting `data_dir/thumbs` costs CPU to regenerate and nothing
  else.
- **XMP sidecars** are read on upload and optionally written back when
  `sidecar_write_back: true`.

## Health checks

`GET /health` and `GET /healthz` answer `200` while the database responds and
`503` when it does not, and stay reachable during maintenance mode. Point your
load balancer, tunnel or container `HEALTHCHECK` at them — the `stainich
healthcheck` command needs neither `curl` nor `wget` in a scratch image. See
[Configuration](CONFIGURATION.md#observability-endpoints) for `/metrics`.
