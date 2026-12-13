# Wave 1, Wave 2, Wave 3, Phase 2 and Phase 3: performance, memory and security hardening

Between `8fc9cc3` and `760bfb7` the service went from answering a person search
with HTTP 500 while holding roughly 218 MiB resident, to answering the same
search in a tenth of a second while holding 56.8 MiB. Three waves of changes
made that difference: Wave 1 repaired the query that was broken and reclaimed
the space the database was wasting, Wave 2 bounded the work a request, a burst
or a backup could set in motion, Wave 3 put the searches on covering indexes and
moved the clip matrix out of the heap onto a mapped file.

The host has not changed: 2 cores, roughly 952 MB of RAM, `MemoryMax` at
402,653,184 bytes, one 1.4 GB SQLite file, and a phone-shaped client that keeps a
sync stream open while it renders thumbnails and uploads. Every number below was
taken there, over the public tunnel, so each one includes the network round
trip. The earlier endpoint measurements in [`performance.md`](performance.md)
still stand; this file is the record for what the waves changed on top of them.

## Result

| Measurement | Before | After |
| --- | ---: | ---: |
| `GET /api/people?size=1` | 3.13 s | 0.10 s |
| `POST /api/search/metadata`, `personIds` filter | HTTP 500 | HTTP 200, 0.39–0.57 s warm |
| `POST /api/search/metadata`, OCR `query` | 0.697 s | 0.143–0.38 s |
| `GET /api/people/{id}/statistics` | — | 0.083 s |
| Service `MemoryCurrent`, steady state | ~218 MiB | 56.8 MiB |
| `VmRSS` / `RssAnon`, steady state | — | 51.7 MiB / 45.0 MiB |

The memory figure is `systemctl show stainich -p MemoryCurrent` after the restart
that installed Wave 2, settled. `RssAnon` is the part the process itself owns;
the gap to `VmRSS` is the file-backed clip matrix, which is why moving that
matrix out of the Go heap mattered more than trimming a cache would have.

## Store and memory

Commits `8fc9cc3`, `850df8c`.

### The person search that returned 500

`QueryAssets` built its person filter by concatenating SQL: an unterminated
`'locked` string literal, no `DISTINCT` after the join against the person-asset
table, and filters that were dropped when the query was driven from the person
side rather than the asset side. The broken literal is what produced the 500;
the missing `DISTINCT` is what would have produced duplicated rows had it
parsed. The filter list is now built once for both directions, every predicate
survives the person-driven path, and the endpoint answers 200 with the warm
timings in the table above.

### The dead JSON in `jobs.result`

Every completing job transaction already writes its answer into the table that
owns it, and `CompleteJob` was then copying the same JSON into `jobs.result`
anyway for `clip`, `face`, `face-embed` and `ocr`. The copy was never read back.
It is now skipped for exactly those four types; `clip-text` keeps its result
because the embedding it carries *is* the answer a waiting search reads.

The rows already written were pruned in throttled 500-row `BEGIN IMMEDIATE`
batches, never one transaction over the whole table:

| | |
| --- | ---: |
| Dead rows removed | 75,327 |
| Payload freed | 461.1 MiB |
| Freelist pages reclaimed | 85,396 (349.8 MiB) |
| Further internal page space | ~111 MiB |

### The clip matrix leaves the heap

The resident int8 matrix used for smart search was a Go slice and was rebuilt
on every start. It is now a mapped file per owner, `clip-matrix-<owner>.bin`:
a 64-byte header (`PCLMAT01` magic, count, dims, the `built_at` of the
`clip_index_state` it was built from) followed by the ID block and the flat int8
vectors, each starting at a cache-line-aligned offset. Split that way, the
36-byte ID block and the vector block are two contiguous reads rather than an
interleaved pair.

| | |
| --- | ---: |
| Heap moved off the Go runtime | ~121 MiB |
| Warm reload | ~1 ms |
| Rebuild on start | no longer needed |

Mapping introduces its own failure mode, so the lifecycle is explicit: an
`RWMutex` guards map and unmap, the unmap happens only when no scan can still
hold the slice, and a 360 MiB ceiling refuses a matrix large enough to exhaust
the box before it is mapped.

### The centroid cache

Face matching reloaded the owner's `person_embeddings` — 15.85 MiB per job, at
512 dimensions per centroid — on every job. `recognition.go` now keeps one flat
per-owner `centroidSet`: `personIDs[i]` and `counts[i]` describe
`vecs[i*512:(i+1)*512]`, so a job indexes into one allocation instead of
rebuilding one.

### FTS keyed by rowid

`assets_fts.asset_id` is `UNINDEXED`, so `reindexAsset` and `HardDeleteAssets`
could not look a row up by asset and fell back to a full FTS scan of about 0.5 s
per call. The one-time `assets_fts_rowid_v1` migration aligns
`assets_fts.rowid = assets.rowid` across 221,314 rows with 0 mismatches, which
turns both into O(log N) rowid lookups. The rebuild writes `rowid` explicitly
and fills every column — file name, mime type, type, description, city, state,
country, make, model, lens, profile description and OCR text — because this is
the rebuild path that dropped OCR text once before.

### Paging people in SQL, and waiting without polling

`GET /api/people` read every person row and paginated in Go. `ListPeoplePage`
pages in SQL over a new `idx_people_owner_hidden_name` index
(`owner_id, is_hidden, name, id`), which is what takes the request from 3.13 s
to 0.10 s including the round trip. Job completion was also found by a 50 ms
busy-poll on the result row; `WaitJobResult` waits on the completion itself.

### Read-side helpers

`SnapshotGzipTo(io.Writer)` streams a database snapshot through the compressor
instead of materialising it first, and the store gained the narrow reads the
handlers were faking with full-table ones: `GetDeviceAssetExternalIDs`,
`CountPersonAssets`, `GetAssetForThumb`, and a batched `AssetsByIDs`.

The reader pool was retuned with them: 6 maximum open connections, 2 idle, 2
minutes idle eviction, 512 KiB page cache per connection. The previous 3
connections queued a long-lived sync stream in front of thumbnail reads, which
was visible as 8.5 s on `/users/me` against a query that measured 0.5 s.

## Media and storage

Commits `e207376`, `985c577`, `622123d`.

### Scale before orientation

`internal/media/thumb.go` used to rotate the decoded image at full size and
scale afterwards, so a portrait photo paid for an extra full-resolution RGBA
buffer and a full-size pass. `scaleOriented` now scales into a buffer the size
of the *display* bound and writes the orientation into the destination pixels
directly, never through the `color.Color` interface.

The transform is bit-identical across orientations 1–8, asserted against a
per-orientation fixture in `thumb_orient_test.go`. A 2000×1500 portrait photo
thumbnailed to 250 px:

| | Latency | Bytes/op | allocs/op |
| --- | ---: | ---: | ---: |
| rotate then scale | 6.40–7.20 ms | 790 KB | 188,004 |
| scale then orient | 1.62–2.25 ms | 377 KB | 6 |

### Two bounded caches

`RenderVideoPlaceholder` renders the same cinema card for every card of the
same variant, so it is now behind a `sync.Once`: 245–770 ns/op and 1 alloc, with
the encoded bytes shared rather than re-encoded per request.

The ranged reader behind video thumbnailing dropped from 1 MiB to 256 KiB
blocks, which caps a single video's residency at 2 MiB instead of 8 MiB. That is
a deliberate trade of a few extra ranged requests for a bounded per-video cost
on a host this small.

### The disk thumbnail cache is bounded

The on-disk thumbnail cache had no ceiling: it grew with the library and only
ever lost entries to manual deletion. `media.ThumbCache` now has
`SetMaxBytes`, `Prune` and a `NotifyWrite` hook, wired to `thumb_cache_max_gb`
and to the face-crop writes that share the directory.

Eviction is oldest-`mtime` first, down to 15% of the limit, with hysteresis so a
burst of small writes does not start a sweep per write. Two floors keep the
pruner from becoming the problem: 16 MiB of new writes and 5 minutes between
sweeps. In-flight temporaries are skipped by their `.tmp-` prefix — `thumb.go`
writes `.tmp-thumb-*` and the face crops `.tmp-face-*` — because deleting a file
another goroutine is still writing is worse than being 16 MiB over.

## API, security and the reverse proxy

Commits `f0510ad`, `94a9d59`, `622123d`.

### Bounded work per burst

- The `w5ThumbLocks` map grew one entry per requested thumbnail and never
  shrank. It is replaced by `[256]sync.Mutex` stripes: bounded memory, no map
  growth, no cleanup path to leak.
- Uploads are de-duplicated on `x-immich-checksum` *before* spooling the body,
  so a duplicate costs a lookup rather than a full write, and `w5AcquireDecode`
  keeps a burst from starting more decodes than the slots allow.
- The negative video codec cache is capped at 1024 entries with a 1 hour TTL; a
  file that will not decode stays a cheap answer without the cache becoming a
  second copy of the library.
- The credential cache holds 64 entries for 30 seconds and is invalidated on
  mutation, so it cannot outlive a password change.

Person face crops are now cached on disk like the thumbnails rather than
re-cropped per request.

### CORS stopped reflecting origins

The handler echoed whatever `Origin` it was given, together with
`Access-Control-Allow-Credentials: true`. Any page could therefore read
authenticated responses. The allowlist is now exactly three sources: an explicit
`allowed_origins`, the origin of `public_url`, and same-origin requests. An
unknown `Origin` receives neither header. `cors_test.go` drives the three cases
plus the arbitrary-origin refusal.

### Proxied requests are told the truth

Behind the tunnel, everything arrived as plain HTTP from a private address, so
auth cookies were issued without `Secure` and every client looked like the proxy.

- `CF-Connecting-IP` is honoured only from a configured `trusted_proxies` peer;
  from anywhere else it is an attacker-controlled string.
- `X-Forwarded-Proto: https` produces `Secure` auth cookies — and is ignored
  from an untrusted peer, so a direct caller cannot downgrade the attribute or
  claim TLS it does not have.
- `streamBaseForRequest` returns no base URL for a public client when the
  configured `stream_base_url` is a private IP literal. The handler then falls
  through to `ProxyStream`, an in-process zero-buffer copy, instead of handing a
  phone a URL it can never reach. The LAN alternative stays on
  `lan_stream_base_url` for requests that already come from the private side.

### Auth attempts are rate limited

Login, PIN and shared-link authentication share a per-IP limiter: 1024 keys
maximum, 10 burst, 10 refills per minute, HTTP 429 with `Retry-After` when
exhausted. When the table is full, idle buckets are evicted first so a flood of
distinct source addresses cannot displace the buckets that are actively
throttling. Shared-link password comparison moved to
`subtle.ConstantTimeCompare`.

### Backups and archives stream

`handleStainichBackup` and the CLI `stainich backup` write through
`SnapshotGzipTo(io.Writer)` instead of building the archive in memory, which is
what keeps a backup from being the largest allocation the process ever makes.
`handleDownloadArchive` uses the narrow reads above (`ListPeoplePage`,
`CountPersonAssets`, `GetDeviceAssetExternalIDs`, `GetAssetForThumb`, batched
`AssetsByIDs`) rather than loading the library to answer a size question.

## Workers

Commit `e65f326`.

The CLIP, face and OCR workers each reconnected per request, so every job paid a
TCP and TLS handshake to the API. Each now holds a thread-local HTTP/1.1
`KeepAliveClient`, proven against real sockets on loopback rather than a mocked
library, which is the only way to show that a pooled connection surviving an
idle peer is handled by reconnecting instead of failing the job.

Alongside it: half-model lazy loading behind `--types` (a `clip-text` job never
loads the visual encoder), exponential backoff on the CLIP idle poll instead of
a fixed interval, one reusable 640² letterbox canvas on the face detector rather
than a per-photo allocation, and ONNX Runtime session thread pools bounded to
one inter-op thread with a small intra-op pool.

The suite is standard library only, mocks nothing about HTTP, and runs with:

```sh
python3 -m unittest discover -s workers -p 'test_*.py'
```

44 tests, all passing. Wave 3 fixed two worker bugs the wave left behind; the
suite is 47 tests now.

## Wave 3: the cold start closes

Commits `590cfe5`, `760bfb7`. Same host, same 1.4 GB database, measured over the
same public tunnel.

### The search the covering indexes fixed

The query Wave 1 and Wave 2 left visible in "Still slow, on purpose" was reading
`asset_exif` and `asset` per row to answer a filter that touched only indexed
columns. Two composite indexes now carry every column the filter and the sort
read:

- `idx_assets_owner_type_del_date_vis` for the typed search,
- `idx_assets_owner_del_date_vis` for the untyped one.

`EXPLAIN QUERY PLAN` is pinned in the store tests, so a plan that stops saying
`COVERING INDEX` fails the build rather than silently regressing latency. Live,
on a 193,310-image library:

| Measurement | Before | After |
| --- | ---: | ---: |
| `POST /api/search/metadata`, `type: "IMAGE"`, cold | 60 s timeout (17 s warm) | 8.31 s cold |
| same, warm | 17 s | 0.86–1.7 s |
| same, unfiltered over 216,416 assets, warm | — | 1.11–1.94 s under 15% CPU |

The cold number is still seconds, but it is a sequential read of a covering
index instead of a timeout, and the CPU stays near idle throughout.

### The clip matrix is a mapped file

The matrix the smart-search path scans was being reloaded from SQLite on every
restart: 255 s of query time attached to the process heap. It now lives in
`clip-matrix-<owner>.bin` in `data_dir`, built atomically on the deployment host
(temporary file, `fsync`, rename) in 21.6 s for 221,027 × 512 int8 vectors —
115.5 MiB — and `mmap`ed read-only by every process that needs it.

The point is where those bytes are charged. After a rebuild the process held
`RssFile` at 121,452 kB while `RssAnon` stayed at 69,764 kB (68.1 MiB): the
matrix is page cache the kernel can drop under pressure, not anonymous memory
the OOM killer counts. Warm smart-search queries answered in 2.1–4.7 s with zero
OOM kills and zero dropped connections across the rebuild.

Two guards keep it honest. `invalidateClipMatrices` clears the persisted
`"no vectors"` disabled state once `BuildClipIndex` finds vectors again, so a
library that gained embeddings is not stuck on the metadata fallback forever;
the RSS-cap guardrail stays one-way, refusing a rebuild on a host that cannot
afford one, rather than flapping.

### Cached avatars no longer touch EXIF

`handlePersonThumbnail` resolved the person to an asset through the full asset
path, which loaded `asset_exif` for an image whose avatar bytes were already on
disk. It now goes through `GetAssetForThumb`: zero `asset_exif` queries on a
cached avatar hit, 0.09 s for a cached avatar live.

### Two worker bugs

`workers/clip/worker.py` raised `NameError` on a claim whose `assetId` was
empty, losing the job instead of reporting it, and `Tokenizer.encode` raised
`KeyError` on a piece missing from the vocabulary and emitted the characters of
the `</w>` marker as tokens when it did not. Both are fixed and covered: 47
Python worker tests pass.

### The public path, end to end

Verified against the public tunnel rather than loopback: a public range request
returns `HTTP/2 206 Partial Content` served by the in-process zero-buffer
`ProxyStream`, with no redirect to a private address; `/api/system-config`
surfaces the `externalDomain` clients actually reach; and the CORS allowlist
refuses an unlisted origin over public HTTPS instead of reflecting it.

## Phase 2 (2026-12-13): the live deployment after the release

Commits `0f36ba3`, `79e1eaa`, `71bf787`, `d27b8a0`.

Phase 2 added no routes. It removed work from the routes that were already
there, and it was measured on the deployment rather than on a copy: 221,315
assets, one 1.4 GB SQLite file, a single core under `CPUQuota=15%`, every number
below taken over the public tunnel. Of those assets, 216,417 were live and not
locked at the time of the run.

### What landed

- **Counting is O(1).** `CountAssets` used to walk the filtered set to answer a
  size question. A trigger-maintained `asset_usage_counts` table now carries the
  per-user totals that `GetUserUsage` and `GetStats` read, and `CountAssets`
  fast-paths to the same rows, so a profile page costs one read instead of a
  scan.
- **Indexes for the scans Wave 3 left.** `idx_assets_owner_vis_del_mmdd` serves
  `ListMemoriesOnThisDay`, whose "on this day" sort reads a month-day no
  existing index carried. `idx_asset_exif_geo` covers the whole `GetMapMarkers`
  scan *including* its `visibility <> 'locked'` predicate, which closed a
  privacy bug on the way: a locked asset's GPS could reach the map. The new
  paginated `ListPeopleAfterLimit` is backed by `idx_people_owner_update`.
- **Less work per response.** `GetTimeBucketRows` answers a timeline bucket in
  one slim query into a typed `timelineBucketDTO`; `RandomAsset` no longer sorts
  a result set to pick one row; `ListPeoplePage` replaces the full person load
  in `handleSearchPerson`; `w5MemoryDTO` and `w5AlbumByID` batch their entity
  reads; `SearchSuggestions` reads only what a suggestion needs.
- **The encoder got cheaper.** `dotInt8` is unrolled 8× across a 512-dimensional
  vector, worth 10–15% on the smart-search scan.
- **Compression at the API edge.** A pooled `gzip.BestSpeed` middleware
  compresses API responses and streams through a `Flusher`, so a sync stream is
  never buffered in order to be compressed. Inside that stream, a cancelled
  client now stops the server's scan instead of letting it finish, the writer is
  a pooled 32 KiB `bufio.Writer`, and the frames are typed DTOs. `ProxyStream`
  uses the same pooled 32 KiB buffers, and its upstream `HEAD` is fixed.
- **The Web UI ships pre-compressed.** `index.html` and `app.js` are gzipped at
  build time and served with a strong SHA-256 `ETag`, so a repeat visit is a
  `304 Not Modified`: the UI went from 161.5 KB to 39.6 KB on the wire.
  `/archive` is a real SPA route instead of a 404, both script tags carry
  `data-cfasync="false"` so Cloudflare's Rocket Loader stops injecting a loader
  this app does not want, and three UI bugs are gone: the Admin `database`
  statistics, the Explore array filters, and the cropped avatars on People.
- **A negative cache with a bound.** A video that will not decode is remembered
  for 24 hours in a 4096-entry table, the same shape as the codec cache, so the
  file stays one cheap answer.

### The endpoints, before and after

| Measurement | Before | After | After, gzip |
| --- | ---: | ---: | ---: |
| `GET /api/users/me` | 12.50–31.01 s | 0.103 s | — |
| `GET /api/stainich/stats` | 1.603 s | 0.131 s | 0.108 s |
| `POST /api/search/metadata`, page 1, 100 assets | 0.934–2.028 s | 0.137 s | 0.146 s |
| `POST /api/search/statistics`, `{}`, 216,417 live assets | OOM risk | 0.092 s | — |
| `POST /api/search/statistics`, VIDEO and favourite | 45 s timeout | 0.684 s | — |
| `GET /api/search/person?name=a` | 3.501 s | 0.395 s | 0.270 s |
| `GET /api/memories` | 1.174 s | 0.421 s | 0.103 s |
| `GET /api/map/markers`, 13,134 pins | 26.394 s | 1.928 s | 1.564 s |
| `GET /api/timeline/bucket` | 0.208 s | 0.269 s | 0.091 s |
| `POST /api/search/random`, `{}` | 2.662 s | 0.999 s | 0.257 s |
| `GET /api/search/suggestions?q=a` | 8.324 s | 2.607 s | — |
| `POST /api/search/smart`, warm | — | — | 1.593 s |

The gzip column is what a client actually receives, and the bodies behind it
shrank further: `POST /api/search/metadata` 142,191 B to 20,204 B (7× smaller),
`/api/memories` 143,081 B to 16,325 B (8.8×), `/api/map/markers` 1,843,734 B to
372,690 B (5×), `/api/timeline/bucket` 19,848 B to 5,296 B, and
`/api/search/smart` 16,524 B to 3,173 B. Cloudflare answered
`cf-cache-status: DYNAMIC` throughout, so each figure is origin time plus one
round trip with nothing served from an edge cache. The smart-search row was only
measured with compression on, which is why its columns are empty.

Four rows deserve reading honestly:

- `GET /api/timeline/bucket` is 61 ms *slower* before compression. The slim query
  saved less than the middleware costs; the number a phone pays is the 0.091 s in
  the last column.
- The filtered `statistics` figure is the settled one. It still spikes on a cold
  cache — the 0.684 s is a warm measurement, not a worst case.
- `GET /api/search/suggestions` is 3.2× faster and still the slowest endpoint in
  the table, because the remaining cost is the city scan rather than the query
  around it. That scan is Phase 3.1's first item.
- `GET /api/users/me` spent 12–31 s in the count alone. Its 0.103 s is the O(1)
  table plus the 5 minute cache in front of it.

### The binary and the restart

`linux/amd64` with `-tags vthumb -trimpath -ldflags="-s -w"` measures 14,704,824
bytes (14.02 MiB). Against the tree before Phase 2 that is 61,440 bytes larger;
the untagged `linux/amd64` build moved 53,248 bytes to 13,951,160 bytes, and the
tagged `linux/arm64` build did not move at all at 13,697,208 bytes — the same
section-padding effect the module rename produced. `README.md` carries the three
figures.

A clean warm restart answered `200 pong` in 3.16 s, a clean stop lost no WAL
content and took 3.39 s, and the one-time pass that built the new indexes and
backfilled `asset_usage_counts` over the library finished in 58.67 s. The
backfill runs once per database, not per start.

### Idle memory, and the caveat on the baseline

| Measurement | Before deploy | After, settled |
| --- | ---: | ---: |
| Service `MemoryCurrent` | 254 MiB | 8.5 MiB |
| `VmRSS` | 41.9 MiB | 19.5 MiB |

`RssAnon` settled at 7.3 MiB, the Go `heapAlloc` at 7.7 MB, and the process ran
6 threads. The baseline in that table was taken while the old binary was under
memory pressure, so the delta is not Phase 2's code alone: some of it is the GC
pressure that went away once the process stopped allocating its way toward the
cap. The after numbers are `systemctl show`, settled.

### The static UI, on the wire

- Rocket Loader's injected script is gone. Both script tags carry
  `data-cfasync="false"`, so the URL the edge used to fetch and rewrite is no
  longer rewritten.
- `/app.js` is pre-gzipped, 105,164 B to 25,562 B, and a conditional request
  answers `304 Not Modified` from a strong SHA-256 `ETag` in 3.0 ms at the
  origin and 0.154 s at the edge.
- `/archive` answers `200` instead of `404`.

## Phase 3 (2026-12-13): full feature parity and live verification

Commits `54dfb44`, `c126e58`, `e2b0183`, `eb6d3af`, `99ba914`, `fe4c153`,
`c21aad3`, `f26ff82`, `d1b95e3`, `8911c8f`, `cffe673`, `db013fc`, `9610c5e`,
`eb30afa`, `23dfc0e`, `b826fdf`, `9c4b614`, `d650c68`, `32458f5`.

Phase 3 closed the feature surface rather than tuning what was already there.
All twelve items landed with **zero new Go dependencies** — `go.mod` and
`go.sum` are untouched across the whole phase — and the API moved from 265
route patterns covering 248 of the 287 v3.4.2 operations to **280 patterns
covering 262**, which the parity ledger reads as 25 missing, one of them
unverified (`docs/api-parity.md`). `featureLevel` is now
`ServerFeatureLevel.Passkeys` (2), so the capability guard holds every passkey
route to the number the version endpoint reports, and the six named `admin`
operations that were missing all answer.

### What landed

- **Storage.** A local filesystem backend beside WebDAV (`c126e58`).
- **Formats.** Pure-Go RAW embedded-JPEG previews and Motion Photo playback
  (`e2b0183`, `eb6d3af`).
- **Workers.** An offloaded media-thumb worker and a CLIP worker aligned to
  `ViT-B-32__openai` (`99ba914`, `fe4c153`).
- **Geodata.** An offline reverse geocoder over a grid-bucket SQLite schema,
  zero idle RSS, wired into the API, upload and scanner (`c21aad3`, `f26ff82`,
  `d1b95e3`).
- **Dedup.** Perceptual dHash with MIH and CLIP-bucket near-duplicate detection
  (`8911c8f`, `cffe673`).
- **Passkeys.** WebAuthn Level 2 with a stdlib CBOR and COSE verifier, and the
  `featureLevel` bump that goes with it (`db013fc`, `9610c5e`).
- **Identity.** Stdlib OIDC/OAuth2 with PKCE and a JWKS verifier, plus account
  linking (`eb30afa`, `23dfc0e`).
- **Live surface.** A bounded in-memory event hub for Socket.IO and a stdlib
  SMTP mailer (`b826fdf`), wired with runtime settings and the admin integrity
  reports (`9c4b614`).
- **Web UI.** Smart Search, Memories, multi-select ZIP and bulk actions, People
  merge and hide (`54dfb44`); shared-link download info and ZIP archives
  (`b8e404e`), and the remaining Sync v2 entities (`0e4a6c3`).
- **The measured pair.** `/api/duplicates` and explore's per-city lookups now
  read the small maintained tables instead of the library (`d650c68`,
  `32458f5`).

### The binary after all twelve

Same flags as every earlier figure — `-trimpath -ldflags="-s -w"`, Go 1.25.5,
`CGO_ENABLED=0`:

| Build | Phase 2 | Phase 3 | Delta | MiB |
| --- | ---: | ---: | ---: | ---: |
| `linux/amd64`, `-tags vthumb` | 14,704,824 | 15,556,792 | +851,968 (+5.8%) | 14.84 |
| `linux/amd64`, untagged | 13,951,160 | 14,819,512 | +868,352 (+6.2%) | 14.13 |
| `linux/arm64`, `-tags vthumb` | 13,697,208 | 14,483,640 | +786,432 (+5.7%) | 13.81 |

Twelve features — WebAuthn, OIDC, perceptual dedup, reverse geocoding, SMTP,
the event hub, a second storage backend and RAW/Motion Photo decoding — cost
5.8% on the tagged `amd64` build, and the untagged `amd64` build carries almost
the same absolute growth because the decoders are behind the tag while the
routes are not. The largest of the three is 15,556,792 bytes, still inside the
16 MiB design budget in `ARCHITECTURE.md`, and each figure was measured here on
the current tree rather than carried forward.

### The live verification run

Measured on the same deployment host as every earlier section — 2 visible cores
under `CPUQuota=15%`, `MemoryMax` 402,653,184 — over the public HTTPS listener,
so HTTP/2 and gzip are in every number and each includes the round trip. The
library at the time of the run: 221,315 assets, 494.36 GB. A cold request is
the first one after a restart.

| Measurement | Original | Before the small-table fix | After |
| --- | ---: | ---: | ---: |
| `GET /api/search/explore`, 12 cities | 42 s | 5.53 s | 0.121–0.270 s |
| `GET /api/duplicates` | 23.4 s (11.2–38.0 s) | — | 0.095–0.124 s |
| `GET /api/search/cities`, 97 cities | 9.5 s | — | 0.092–0.131 s |
| `GET /api/search/suggestions?query=a` | — | 2.61 s | 0.20–0.70 s |
| `GET /api/view/folder/unique-paths`, 916 folders | empty stub | — | 0.094–0.135 s |

`/api/search/suggestions` is the one row that is still hundreds of
milliseconds. It reads every distinct city name out of `asset_city_counts` and
orders them by count to suggest the largest places first, so its cost tracks the
number of place names rather than the size of the library; only when no city
matches the prefix does it fall back to a 500-row camera scan joining `assets`
to `asset_exif`. Everything else on that table is a primary-key or narrow-index
read.

The routes Phase 3 added answer at the same scale, which is the point of
measuring them live rather than asserting parity from a route table:

| Measurement | Result |
| --- | ---: |
| `GET /api/users/me` | 0.085 s |
| `GET /api/passkeys` | 0.091 s |
| `GET /api/admin/integrity/summary` | 0.109 s |
| `GET /api/socket.io/?EIO=4` | 0.118 s |
| `/app.js` | 32,709 B gzipped, `304` in 0.102 s |

The static bundle grew from 25,562 B to 32,709 B on the wire with the new UI,
and a conditional request still costs 0.102 s through the edge because the
strong `ETag` answers before any body is built.

A warm restart on that host was ready in 2.625 s, reported `NRestarts=0`, left
zero failed units, and settled at `VmRSS` 25.0 MiB with `MemoryCurrent`
15.4 MiB once the scanner went idle. That is the graceful-shutdown repair from
`performance.md` holding on a real unit: the stop takes under a second and the
start does not inherit a wedged long-poll.

### The one-time cost, stated honestly

Phase 3's guards needed a schema migration on the live 221,315-row database:
backfilling `assets.folder_path`, the `asset_folder_counts` and
`asset_city_counts` aggregates, and `idx_assets_owner_folder`. Under
`CPUQuota=15%` that took 19m16s — 1,156 s wall, 116 s of CPU, peak cgroup
memory 320.2 MiB against the 384 MiB cap — with zero OOM kills, zero errors and
zero WAL loss. It runs once per database, not per start, and it is the reason
`/api/view/folder/unique-paths` and the city endpoints can answer in
milliseconds afterwards. A host with less headroom should expect the same wall
time or run the backfill before pointing traffic at the new binary.

## Still slow, on purpose

After three waves, no search path is unindexed. What remains slow is
legitimately expensive work: a cold `POST /api/search/metadata` over the whole
library still costs seconds (8.31 s measured above), because it reads a large
result set off a cold page cache, and smart search on a cold matrix costs
seconds to attach 115.5 MiB of mapped vectors. Both are bounded work with a
predictable cost, not a scan that should have been an index lookup, and both
improve on their own once the cache is warm.

## Re-measuring

```sh
# endpoint latency with the deployment's API key; STAINICH_URL is its base
K=$(cat ~/.config/stainich/face-worker.key)
for ep in "/api/people?size=1" "/api/people/$PERSON/statistics"; do
  curl -s -o /dev/null -w "$ep %{http_code} %{time_total}\n" \
    -H "x-api-key: $K" "${STAINICH_URL:?}$ep"
done

# steady-state memory, after the restart has settled
systemctl show stainich -p MemoryCurrent -p MemoryPeak -p MemoryMax

# the thumbnail fast path, and that every orientation stays bit-identical
go test ./internal/media -run TestThumbOrientation -bench Thumb -benchmem
go test ./internal/media -run TestThumbOrient -bench RenderVideoPlaceholder

# the store-side guards
go test ./internal/store -run 'TestClipMatrix|TestFTSRowid|TestListPeoplePage'
go test ./internal/api -run 'TestCORS|TestAuthRateLimit|TestProxyStream'
```

## Related records

- [`db-recovery-2026-12.md`](db-recovery-2026-12.md): the corruption that made the
  reclaim in the store section necessary, and the durability hardening that
  preceded these waves.
- [`performance.md`](performance.md): the `/api/jobs` and `/api/queues` scan
  measurement, and the explore and duplicates endpoints that now read the
  maintained small tables instead of the library.
- [`format-parity.md`](format-parity.md): the video rotation and XMP numbers the
  thumbnail fast path builds on.
- [`ml-parity.md`](ml-parity.md): the CLIP and face pipelines whose worker
  transport and model loading changed in `e65f326`.
