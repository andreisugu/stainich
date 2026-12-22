<div align="center">

  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-light.svg">
    <img alt="Stainich logo" src="docs/assets/logo-light.svg" width="92">
  </picture>

  <h1>Stainich</h1>

  <p>
    <strong>Single-binary, pure-Go Immich v4.0.1-compatible photo &amp; video library.</strong><br>
    One static Go binary · SQLite in WAL mode · ~15–35 MiB RAM · no Postgres, Redis, ML container or ffmpeg
  </p>

  <p>
    <a href="https://github.com/andreisugu/stainich/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/andreisugu/stainich/ci.yml?branch=main&style=flat-square&label=CI" alt="CI"></a>
    <a href="https://github.com/andreisugu/stainich/releases/latest"><img src="https://img.shields.io/github/v/release/andreisugu/stainich?style=flat-square&label=Release" alt="Latest Release"></a>
    <img src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.25+">
    <img src="https://img.shields.io/badge/RAM-~15--35%20MiB-6366f1?style=flat-square" alt="RAM ~15-35 MiB">
    <a href="LICENSE"><img src="https://img.shields.io/github/license/andreisugu/stainich?style=flat-square" alt="License AGPL-3.0"></a>
    <a href="https://discord.gg/hMpK3QpXKn"><img src="https://img.shields.io/badge/Discord-hMpK3QpXKn-5865F2?style=flat-square&logo=discord&logoColor=white" alt="Discord hMpK3QpXKn"></a>
  </p>

  <p>
    <a href="#why-stainich">Why</a> ·
    <a href="#screenshots">Screenshots</a> ·
    <a href="#quick-start">Quick Start</a> ·
    <a href="#configuration">Configuration</a> ·
    <a href="#docs">Docs</a> ·
    <a href="https://discord.gg/hMpK3QpXKn">Discord</a>
  </p>

  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png">
    <img alt="Stainich web UI timeline in dark and light themes" src="docs/assets/hero-dark.png" width="880">
  </picture>

</div>

---

> [!WARNING]
> **Early release — `v0.4.1`.** Multi-arch binaries and Docker images are published, the tree builds, vets and tests clean, and the API is pinned by conformance tests — but it has not been run at scale by anyone else, and no upgrade or migration path is promised between releases yet. Treat it as early software to evaluate, not to trust with the only copy of your library.

## Why Stainich?

If you want your photos on your own hardware without adopting Immich's operational weight, Stainich is the front door the official Immich mobile app talks to — served by one process that idles at a rounding error. Originals stay on a WebDAV host or a local disk you already run; metadata lives in a local SQLite database.

The name is Old High German *stain*, "stone", with the *-ich* suffix — "strong as stone" — following the same naming shape as Immich.

| | Full Immich stack | Stainich |
| --- | --- | --- |
| **Containers** | 4–5: Server + Postgres/pgvector + Redis + ML + FFmpeg | **1 static Go binary** |
| **Memory** | 1–2+ GB RAM | **~15–35 MiB RSS** |
| **Database** | Postgres + pgvector, Redis cache | **SQLite in WAL mode** |
| **Binary / image** | Multi-GB images and runtimes | **~14.3–15.0 MiB stripped binary** |
| **Video** | FFmpeg transcoding pipeline | **Plays as stored** — optional pre-encoded tree, opt-in `-tags vthumb` thumbnails |
| **ML** | In-stack ML container | **Optional offloaded workers** (face / CLIP / OCR) |
| **Mobile app** | Official Immich app | **Official Immich v4.0.1 app**, `featureLevel: 4` |

## Screenshots

<p align="center">
  <a href="docs/assets/hero-dark.png"><img src="docs/assets/hero-dark.png" alt="Stainich timeline, dark theme" width="49%"></a>
  <a href="docs/assets/hero-light.png"><img src="docs/assets/hero-light.png" alt="Stainich timeline, light theme" width="49%"></a>
</p>
<p align="center">
  <a href="docs/assets/albums-dark.png"><img src="docs/assets/albums-dark.png" alt="Stainich albums view with a pinned album" width="49%"></a>
  <a href="docs/assets/mobile-dark.png"><img src="docs/assets/mobile-dark.png" alt="Stainich mobile PWA at 390x844" width="23%"></a>
</p>

> [!TIP]
> The hero screenshot above adapts to your GitHub light or dark theme — Stainich ships **System / Light / Dark** theme sync and an installable PWA. All four screenshots are real captures of the embedded web UI running against a synthetic demo library. The official **Immich v4.0.1 mobile app** works against Stainich unmodified: point it at your `public_url` (no `/api` suffix) and sign in with the account you created.

## Quick Start

Two ways in, fastest first. Both end at the same built-in setup screen: open the web UI, create the first account, and that account becomes the administrator.

### Option 1: Docker Compose *(60-second start)*

```bash
mkdir -p data photos                  # the container runs as UID/GID 1000 — pre-create so they belong to you
curl -fLO https://raw.githubusercontent.com/andreisugu/stainich/main/docker-compose.yml
curl -fLO https://raw.githubusercontent.com/andreisugu/stainich/main/.env.example && cp .env.example .env
docker compose up -d                  # then open http://localhost:2283
```

The image is `ghcr.io/andreisugu/stainich:latest` (`:latest-vthumb` adds the opt-in H.264 video-thumbnail decoder; versioned tags are published too). Behind a reverse proxy, set `STAINICH_PUBLIC_URL` to the public https origin and `STAINICH_TRUSTED_PROXIES` to the proxy's address in `.env`.

### Option 2: Prebuilt static binary *(Linux · macOS · Windows)*

Download the archive for your platform from [Releases](https://github.com/andreisugu/stainich/releases/latest) — `linux` `amd64`/`arm64`/`armv7`/`armv6`/`riscv64`, `darwin` `amd64`/`arm64`, `freebsd` `amd64`, `windows` `amd64`, each with `SHA256SUMS.txt` and a `-vthumb` variant:

```bash
# Linux / macOS — no config file needed
tar -xzf stainich-<version>-linux-amd64.tar.gz
mkdir -p data photos
STAINICH_STORAGE_PATH=./photos STAINICH_DATA_DIR=./data ./stainich serve
# open http://127.0.0.1:2283
```

```powershell
# Windows (PowerShell)
mkdir data, photos
$env:STAINICH_STORAGE_PATH = ".\photos"
$env:STAINICH_DATA_DIR = ".\data"
.\stainich.exe serve
```

**Build from source:** Go 1.25+ and `make build` — see [CONTRIBUTING.md](CONTRIBUTING.md) for the gate commands.

### Requirements

- A storage backend: a WebDAV host (HTTP/HTTPS with Basic auth) **or** a local directory (`storage_path`) holding your media trees — a USB or NFS mount works.
- A writable data directory for `stainich.db`, thumbnails and avatars.
- Go 1.25.0 or newer only if you build from source; every released target builds with `CGO_ENABLED=0`.

## Configuration

No config file is required — the `STAINICH_*` environment variables are a complete configuration on their own, and they override `config.yml` and `secrets.yml` when both exist:

```bash
STAINICH_STORAGE_PATH=./photos STAINICH_DATA_DIR=./data ./stainich serve
```

Every key in `config.yml` has an env var (27 in total), secrets accept `*_FILE` Docker-secret companions, and [`config.example.yml`](config.example.yml) documents every file key with its default. The full reference — all CLI commands, the env-var table, Docker secrets and the `/health` + `/metrics` endpoints — lives in **[docs/CONFIGURATION.md](docs/CONFIGURATION.md)**; deployment shapes (systemd, TLS reverse proxy, signed redirects, SQLite backup/restore, storage backends) live in **[docs/DEPLOYMENT.md](docs/DEPLOYMENT.md)**.

Most-used commands at a glance:

```bash
stainich serve --config /etc/stainich/config.yml   # HTTP API + scanner loop + graceful shutdown
stainich scan --config ... [--force]               # one library walk, JSON summary (run while serve is stopped)
stainich user add --config ... --email ... --name ... --password ... [--admin]
stainich backup --config ... [--out /path/or/webdav/path]   # consistent SQLite snapshot, gzipped
stainich restore --config ... [--file backup.gz]            # verified swap-in, service stopped
stainich healthcheck [--url http://127.0.0.1:2283/health]   # exit 0 only on HTTP 200
stainich version
```

## Features

- **Immich-compatible front door.** 299 `/api` route patterns target the Immich v4.0.1 mobile contract at `featureLevel: 4` — login, API keys, timeline, albums, people, shared links, search, trash, upload and the v2 sync stream. ([parity ledger](docs/api-parity.md))
- **One static binary, one database.** `CGO_ENABLED=0`, ~14.3–15.0 MiB stripped, SQLite in WAL mode as the only database — no Postgres, no Redis, no sidecars. ([design budgets](ARCHITECTURE.md))
- **Frugal at idle.** ~15–35 MiB RSS with a self-imposed 96 MiB soft memory limit and `GOGC=50` set in-process, so it runs comfortably on a 1 GiB VPS or a Raspberry Pi.
- **Pure-Go media pipeline.** EXIF, ThumbHash and 250px/1440px thumbnails are extracted and rendered in-process; the opt-in `-tags vthumb` build adds first-keyframe H.264 video thumbnails. ([format parity](docs/format-parity.md))
- **Two storage backends, one behaviour.** Serve originals from a WebDAV host or a local directory — the same code path either way, with per-library `read_only` guards that refuse writes with a `403`.
- **Installable web UI with live events.** A zero-build embedded PWA with System/Light/Dark themes, and a bounded Engine.IO v4 long-polling hub that pushes uploads, trash and edits to your other sessions.
- **Import from Immich.** `stainich import-immich` reads a plain `pg_dump` (or `pg_dumpall`), maps Immich's library paths onto your prefixes and keeps existing bcrypt password hashes usable.
- **Passkeys and single sign-on, stdlib only.** WebAuthn Level 2 passkeys and an optional OIDC authorization-code flow with PKCE are verified in-process with zero new dependencies; with OAuth off, no client is built at all.
- **Near-duplicate detection.** A 64-bit difference hash with multi-index hashing plus CLIP-bucket cosine grouping powers `GET /api/duplicates`, and `stainich find-duplicates` backfills hashes from cached thumbnails — never from originals.
- **Offline reverse geocoding.** `stainich geodata-update` builds a SQLite gazetteer of city coordinates; with it present, uploads and scans name geotagged assets, and without it the server makes no lookup at all.
- **Consistent backup and restore.** `stainich backup` takes a `VACUUM INTO` snapshot (locally or to WebDAV); `stainich restore` verifies and swaps it in with the service stopped, keeping the outgoing database as a rollback copy.
- **Honest observability.** `/health` and `/healthz` probes plus a stdlib-only Prometheus `/metrics`, gated to loopback or an authenticated admin so a public tunnel never leaks internals.

## Honest Limits

- **No models in the server process.** Face detection, CLIP embeddings and OCR are jobs drained by an offloaded worker; with no worker running, those screens stay empty and smart search falls back to metadata. ([search design](docs/search.md))
- **No transcoding.** Videos play as stored — a pre-encoded tree is served when present, and nothing is converted on demand.
- **One process, one writer.** SQLite runs in WAL mode on a single connection: there is no horizontal scale-out and no external cache.
- **Some routes are shape-compatible placeholders.** Server version history and a few asset extras answer with empty lists so the client keeps working.
- **Version pinning.** The server reports Immich 4.0.1 at `featureLevel: 4`; an app that targets a different API generation may call routes that do not exist here and get a `404`.
- **Early software.** `v0.4.1` has not been run at scale by anyone else, and no upgrade or migration path is promised between releases yet.

## Under the hood

One process owns the HTTP API, the thumbnail pipeline and the scanner; the only runtime dependency is the storage backend you already run.

```mermaid
flowchart LR
  APP["Official Immich app<br/>v4.0.1 · featureLevel 4"]
  PWA["Browser PWA<br/>embedded, zero-build"]
  subgraph host["Your host — one process (~15–35 MiB RSS)"]
    API["Stainich<br/>static Go binary · :2283"]
    DB[("SQLite WAL<br/>stainich.db")]
    TH["Thumbnail cache<br/>250px / 1440px"]
  end
  DAV["WebDAV host or local disk<br/>originals"]
  WK["Optional workers<br/>face · CLIP · OCR"]

  APP -->|Immich API| API
  PWA -->|JSON API| API
  API <-->|metadata| DB
  API -->|renders and caches| TH
  API <-->|originals| DAV
  WK -.->|drains job queue| API
```

Media bytes are either proxied through Stainich or handed out as short-lived signed `302` redirects to a host of your choosing (see [docs/signed-urls.md](docs/signed-urls.md)); metadata never leaves the SQLite file. See [ARCHITECTURE.md](ARCHITECTURE.md) for the resource budgets and module boundaries.

## Pointing the official Immich app at it

1. Install the official Immich mobile app at a version that targets API 4.0.1.
2. Enter your `public_url` (for example `https://photos.example.com`) as the server address — do not append `/api`.
3. Log in with the email and password of the account you created.
4. The app reads `/api/server/features`: faces, smart search and OCR are reported as available but only produce data once a worker drains the job queue; the core flow — timeline, albums, upload and backup, trash, shared links — is served either way.

The wire contract is pinned by conformance tests that drive a real HTTP server, a real SQLite file and an in-memory WebDAV server — but they are not a substitute for trying your app version against your deployment.

## Docs

| Doc | Contents |
| --- | --- |
| [docs/CONFIGURATION.md](docs/CONFIGURATION.md) | Full CLI reference, the 27 `STAINICH_*` env vars, `*_FILE` Docker secrets, `config.example.yml` walkthrough, `/health` + `/metrics` |
| [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) | systemd unit, Docker Compose, TLS & reverse proxy (`trusted_proxies`, `allowed_origins`), signed redirects, SQLite backup/restore, storage backends |
| [CHANGELOG.md](CHANGELOG.md) | Release history in Keep-a-Changelog format (`v0.1.0` → `v0.4.1`) |
| [ARCHITECTURE.md](ARCHITECTURE.md) | Design, resource budgets, API compatibility details, importer mapping |
| [docs/api-parity.md](docs/api-parity.md) | Measured Immich API parity: what the mobile app cannot do yet |
| [docs/format-parity.md](docs/format-parity.md) | File formats and extensions: what Immich handles, what we store, what we can thumbnail |
| [docs/signed-urls.md](docs/signed-urls.md) · [docs/search.md](docs/search.md) | Signed-URL contract and verifier checklist · smart-search and worker design |
| [docs/ml-parity.md](docs/ml-parity.md) · [docs/performance.md](docs/performance.md) | ML worker parity notes · measured performance numbers |
| [docs/migration-neutral-defaults.md](docs/migration-neutral-defaults.md) · [docs/release-todo.md](docs/release-todo.md) | Neutral path defaults and how to pin the old ones · deferred work and recorded decisions |
| [CONTRIBUTING.md](CONTRIBUTING.md) · [SECURITY.md](SECURITY.md) | Build/test gates, identifier rule, commit style · private vulnerability reporting |

## OS Support

| Platform | Architectures | Package |
| --- | --- | --- |
| Linux | `amd64`, `arm64`, `armv7`, `armv6`, `riscv64` | `.tar.gz` |
| macOS | `amd64`, `arm64` | `.tar.gz` |
| FreeBSD | `amd64` | `.tar.gz` |
| Windows | `amd64` | `.zip` |
| Docker | `linux/amd64`, `linux/arm64` (multi-arch manifest) | `ghcr.io/andreisugu/stainich` |

## Part of the Ultra-Lightweight Pure-Go Suite

Built for low-RAM VPSes, Raspberry Pis, routers, and NAS boxes — run the entire media, automation, and photo stack in under ~60 MiB of RAM total:

| Project | Replaces | Typical RAM | Backend |
| :--- | :--- | :--- | :--- |
| **[Tektifin](https://github.com/andreisugu/tektifin)** | Jellyfin (Direct Play) | ~15 MiB | Local FS / WebDAV + SQLite |
| **[Stainich](https://github.com/andreisugu/stainich)** (this repo) | Immich (Photos &amp; Videos) | ~15–35 MiB | Local FS / WebDAV + SQLite |
| **[Flintarr](https://github.com/andreisugu/flintarr)** | Sonarr + Prowlarr + Seerr | ~12 MiB | FlexGet + Transmission + WebDAV |

## Community & License

Setup questions, bug reports, and feature requests are welcome on Discord: **[discord.gg/hMpK3QpXKn](https://discord.gg/hMpK3QpXKn)**.

Stainich is licensed under the [GNU Affero General Public License v3.0](LICENSE) (AGPL-3.0). The AGPL treats network use as distribution: if you run a modified version as a hosted service, you must offer the corresponding source to the people using that service. Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md), not in a public issue.
