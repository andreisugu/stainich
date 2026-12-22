# Changelog

All notable changes to Stainich are documented in this file. The format is
based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Stainich is pre-1.0 software: minor releases may change behaviour, and no
upgrade or migration path is promised between releases yet.

## [v0.4.1] - 2026-12-22

### Added

- Immich **v4.0.1** API support: the server now reports `4.0.1` and answers
  `GET /api/albums/{id}/contributions`.

### Fixed

- CI: the `vthumb` Docker build no longer overwrites the `:latest` tag.

## [v0.4.0] - 2026-12-22

### Added

- `GET /health`, `GET /healthz` and a stdlib-only Prometheus `GET /metrics`
  (zero new dependencies; loopback-or-admin gated).
- PWA manifest and icon, System/Light/Dark theme sync with an explicit toggle,
  and keyboard focus polish in the web UI.
- `STAINICH_*` environment overrides for every config key, env-only boot with
  no config file, `*_FILE` Docker Secrets companions, and the `stainich
  healthcheck` command.
- Non-root multi-arch `Dockerfile`, `docker-compose.yml`, `.env.example` and
  GHCR image publishing (`:latest`, `:latest-vthumb`, versioned tags).
- Phase 6 self-hoster ergonomics: docs, live checks and release tooling.

## [v0.3.0] - 2026-12-21

### Added

- Immich **v4.0.0** parity layer: the server reports `4.0.0` with
  `featureLevel: 4` (Passkeys, SyncPendingReset, AlbumPinning), a new v4 store
  layer, and album pinning in the web UI with tolerance for v4 search
  responses.

### Fixed

- Sync joins adapted for small owners; sync transport errors redacted;
  credentials kept out of verifier errors; the v4 pending-reset contract
  aligned.

## [v0.2.0] - 2026-12-16

### Added

- **Passkeys**: zero-dependency stdlib WebAuthn Level 2 (CBOR/COSE verifier,
  ES256/RS256/EdDSA) at Immich feature level 2 — registration,
  authentication, list, read, rename and delete.
- **Single sign-on**: stdlib OIDC authorization-code flow with PKCE, discovery,
  JWKS and ID-token verification, plus conservative account linking.
- **Live events**: bounded Engine.IO v4 long-polling hub so sessions learn
  about uploads, trash, restores and edits without polling; stdlib SMTP mailer;
  six runtime settings mutable over the API; streaming integrity reports.
- **Near-duplicate detection**: perceptual 64-bit dHash with multi-index
  hashing plus CLIP-bucket cosine grouping, `GET /api/duplicates` and the
  `stainich find-duplicates` backfill command.
- **Offline reverse geocoding**: `stainich geodata-update` builds a SQLite
  gazetteer; uploads, scans and `geodata-backfill` name geotagged assets.
- **Offloaded workers**: CLIP, face-embed, OCR and media-thumb jobs drained by
  external workers; smart search ranks CLIP text embeddings with a metadata
  fallback.
- **Media**: pure-Go RAW embedded-JPEG preview thumbnails and Motion Photo
  playback; local filesystem storage backend alongside WebDAV.
- **Web UI**: Smart Search, Memories, multi-select ZIP/bulk actions, People
  merge/hide.
- Sync v2 streams the remaining entities and indexes folder paths; shared
  links gain download info and zip archives; O(1) `asset_city_counts` for
  explore, cities and suggestions.
- Community Discord invite.

### Fixed

- Originals stream the real bytes and phone avatar formats are accepted;
  uploads are answered before decoding; the sync stream no longer scans the
  library and flushes headers early; locked assets no longer leak into album
  and browse queries; `/api/duplicates` and `/api/search/explore` read their
  small tables instead of scanning.

## [v0.1.0] - 2026-12-13

### Added

- **Initial public release**: a single static Go binary implementing the
  Immich **v3.4.2** mobile API (262 of 287 operations recorded in
  `docs/api-parity.md`), so the official Immich app can use it as its server.
- WebDAV storage backend, SQLite in WAL mode as the only database, pure-Go
  thumbnails (250px/1440px) with EXIF and ThumbHash extraction at scan and
  upload time.
- Timeline buckets and pages, albums, people, memories, shared links, metadata
  search, trash, upload with SHA-1 deduplication, and the v2 sync stream with
  persisted checkpoints.
- Locked folder (PIN + session elevation), user profile images, API keys,
  password login with bearer/API-key/cookie auth.
- Offload job queue with a CPU face worker; OCR + CLIP workers and smart
  search backfill complete the Immich worker set.
- Multi-arch release workflow (`linux`/`darwin`/`freebsd`/`windows`, each with
  `SHA256SUMS.txt`) and the `vthumb` opt-in video-thumbnail build.

[v0.4.1]: https://github.com/andreisugu/stainich/releases/tag/v0.4.1
[v0.4.0]: https://github.com/andreisugu/stainich/releases/tag/v0.4.0
[v0.3.0]: https://github.com/andreisugu/stainich/releases/tag/v0.3.0
[v0.2.0]: https://github.com/andreisugu/stainich/releases/tag/v0.2.0
[v0.1.0]: https://github.com/andreisugu/stainich/releases/tag/v0.1.0
