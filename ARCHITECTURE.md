# Stainich v1.0.0 — Ultra-Lightweight Immich v3.4.2-Compatible Server

## Mission & Resource Budgets (`frugal-systems-engineering`)
- **Target Host:** a small always-on Linux VM (1 GiB RAM, 64 GB disk as a reference point) plus any WebDAV host. The signed-URL verifier is optional and configuration-driven; see `docs/signed-urls.md`.
- **Hard Budgets:**
  - Single static Go binary (`CGO_ENABLED=0`, `<= 16 MiB`).
  - Idle RAM: `~20–35 MiB`, systemd `MemoryMax=128M`, `GOMEMLIMIT=96MiB`, `GOGC=50`.
  - **ZERO sidecars:** No Postgres, no Redis/Valkey, no ML container, no `ffmpeg`/`ffprobe` subprocesses.
  - **Zero-hairpin originals & videos:** Serve full originals and videos via short-lived signed `302` redirects to a configured host, or through the built-in zero-buffer streaming proxy when no signer is configured. Both modes are first class.
  - **Lazy SSD thumbnails:** Generate `250px` (`thumbnail`) and `1440px` (`preview`) JPEGs on demand in pure Go (`golang.org/x/image/draw`), cached under `<dataDir>/thumbs/`.
  - **Direct phone uploads:** `POST /api/assets` computes SHA-1, deduplicates, streams straight to the WebDAV `PUT`, extracts EXIF + ThumbHash in pure Go, and inserts into SQLite WAL.
  - **SQLite WAL Invariant (`MaxOpenConns(1)`):** ALWAYS call `rows.Close()` explicitly before running any nested query in the same goroutine to avoid self-deadlock!

## Official Immich v3.4.2 Mobile App Contract
Reference official Immich v3.4.2 TypeScript DTOs & controllers live in `docs/immich-v3.4.2-ref/`.
- **Version:** `GET /api/server/version` -> `{"major":3,"minor":4,"patch":2,"prerelease":null,"featureLevel":1}`. The level is Immich's `ServerFeatureLevel`, not the release version: `1` is password login, `2` is passkeys. Stainich has no `/.well-known/webauthn` or passkey routes, so it advertises `1`; `TestAdvertisedCapabilitiesHaveRoutes` fails if the level and the registered passkey routes disagree.
- **Capability advert:** `GET /api/server/features` reports `duplicateDetection: true` because `POST /api/assets/bulk-upload-check` answers `accept`/`reject` with `reason: duplicate` per asset, and the mobile app uses that flag to run the check before uploading; it does not mean near-duplicate (perceptual) grouping exists. `/api/duplicates` does exist (`GET /api/duplicates`, `DELETE /api/duplicates`, `POST /api/duplicates/resolve`, `DELETE /api/duplicates/{id}`), but it groups by checksum and the partial unique index makes a group of two live assets impossible, so it answers with an empty list. `facialRecognition`, `smartSearch`, `ocr` and `sidecar` are also `true`: the first three are worker-backed - the server runs no models, see `docs/search.md` - and `sidecar` is the XMP packet parsed at upload. `importFaces`, `oauth`, `oauthAutoLaunch`, `email`, `configFile`, `reverseGeocoding` and `realtimeTranscoding` stay `false`.
- **Auth:** `POST /api/auth/login` (accepts bcrypt hashes imported directly from Immich Postgres OR bcrypt hashes created by Stainich!), Bearer `Authorization: Bearer <token>`, `x-api-key`, AND `immich_access_token` cookie!
- **Sync Stream v2 (`POST /api/sync/stream`):**
  - Response header: `Content-Type: application/jsonlines+json`
  - Streams NDJSON lines `{"type":"<SyncEntityType>","data":{...},"ack":"<SyncEntityType>|<updateId>"}`
  - Handles `AuthUsersV1/V2`, `UsersV1`, `AssetsV2` (`duration` = int32 ms nullable!), `AssetExifsV1`, `AlbumsV1/V2`, `AlbumUsersV1`, `AlbumToAssetsV1`, `AlbumAssetsV2`, `AlbumAssetExifsV1`, `PeopleV1`, `AssetFacesV2/V3`, `MemoriesV1/V2`, `MemoryToAssetsV1/V2`, `UserMetadataV1`, `PartnersV1`, `StacksV1`, plus delete tombstones and final `SyncCompleteV1`.
  - Session checkpoints stored in SQLite via `GET /api/sync/ack`, `POST /api/sync/ack`, `DELETE /api/sync/ack`.
- **WebDAV Path Mapping (for the Immich Postgres importer & scanner):**
  - Immich `/data/library/...`, `upload/library/...` or `/usr/src/app/library/...` -> `<upload_prefix>/...` (default `immich/library`)
  - Immich `/data/encoded-video/...` or `upload/encoded-video/...` -> `<encoded_video_prefix>/...` (default `immich/encoded-video`)
  - Immich external libraries `/usr/src/app/external/...`, or any path containing a `Gallery/` segment -> `external/...`
  - Any other host path is left unchanged; map deployment-specific roots with `path_prefixes` in `config.yml`.
  - Every key, its default and a working example live in `config.example.yml`.
  - Upgrading: if a deployment relied on the old default paths, `docs/migration-neutral-defaults.md` lists them and how to pin them explicitly.
- **Import Formats:** `import-immich` streams a plain `pg_dump` unchanged, and a `pg_dumpall` cluster dump (roles, settings, every database) by skipping the cluster preamble and importing only the `immich` database section (fallback: a database named `public`; `--database` overrides). A cluster dump without that section fails with the names it looked for and found, instead of importing decoy databases. Section selection is decided from the dump's `CREATE DATABASE` lines before its first `\connect`.

## Package Ownership (Parallel Worker Boundaries)
- `internal/config/` — Manager (done)
- `internal/store/models.go` — Manager (done)
- **Worker 1:** `internal/store/` (`store.go`, `users.go`, `assets.go`, `albums.go`, `sync.go`, `people.go`, `sharing.go`, `store_test.go`)
- **Worker 2:** `internal/storage/` (`webdav.go`, `webdav_test.go`) + `internal/media/` (`exif.go`, `thumb.go`, `thumbhash.go`, `media_test.go`)
- **Worker 3:** `internal/scanner/` (`scanner.go`, `scanner_test.go`) + `internal/importer/` (`immich_sql.go`, `cluster.go`, `immich_sql_test.go`, `cluster_test.go`)
- **Worker 4:** `internal/api/` (`handler.go`, `auth.go`, `server.go`, `users.go`, `sync.go`, `timeline.go`)
- **Worker 5:** `internal/api/` (`assets.go`, `albums.go`, `search.go`, `people.go`, `sharing.go`, `api_test.go`)
- **Worker 6:** `internal/web/` (`web.go`, `static/{index.html,app.css,app.js,thumbhash.js}`, `web_test.go`) + `cmd/stainich/main.go`
