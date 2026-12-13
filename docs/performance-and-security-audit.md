# Wave 1 and Wave 2: performance, memory and security hardening

Between `8fc9cc3` and `622123d` the service went from answering a person search
with HTTP 500 while holding roughly 218 MiB resident, to answering the same
search in a tenth of a second while holding 56.8 MiB. Two waves of changes made
that difference: Wave 1 repaired the query that was broken and reclaimed the
space the database was wasting, Wave 2 bounded the work a request, a burst or a
backup could set in motion.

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

The memory figure is `systemctl show piclite -p MemoryCurrent` after the restart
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

`handlePicLiteBackup` and the CLI `piclite backup` write through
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

44 tests, all passing.

## Still slow, on purpose

One known slow query remains after both waves: an unfiltered
`POST /api/search/metadata` with `type: "IMAGE"` over roughly 193,000 images is
still slow on a cold page cache. The waves fixed the queries that were broken or
scanned unnecessarily; this one is legitimately reading a large result set, and
the fix is a maintained index or a cache, which is new state and not a
mechanical change. It is left visible here rather than hidden behind a cache
that would only make the warm case look solved.

## Re-measuring

```sh
# endpoint latency with the deployment's API key; PICLITE_URL is its base
K=$(cat ~/.config/piclite/face-worker.key)
for ep in "/api/people?size=1" "/api/people/$PERSON/statistics"; do
  curl -s -o /dev/null -w "$ep %{http_code} %{time_total}\n" \
    -H "x-api-key: $K" "${PICLITE_URL:?}$ep"
done

# steady-state memory, after the restart has settled
systemctl show piclite -p MemoryCurrent -p MemoryPeak -p MemoryMax

# the thumbnail fast path, and that every orientation stays bit-identical
go test ./internal/media -run TestThumbOrientation -bench Thumb -benchmem
go test ./internal/media -run TestThumbOrient -bench RenderVideoPlaceholder

# the store-side guards
go test ./internal/store -run 'TestClipMatrix|TestFTSRowid|TestListPeoplePage'
go test ./internal/api -run 'TestCORS|TestAuthRateLimit|TestProxyStream'
```

## Related records

- [`freevm-db-recovery.md`](freevm-db-recovery.md): the corruption that made the
  reclaim in the store section necessary, and the durability hardening that
  preceded these waves.
- [`performance.md`](performance.md): the `/api/jobs` and `/api/queues` scan
  measurement, and the explore endpoint that was deliberately left alone.
- [`format-parity.md`](format-parity.md): the video rotation and XMP numbers the
  thumbnail fast path builds on.
- [`ml-parity.md`](ml-parity.md): the CLIP and face pipelines whose worker
  transport and model loading changed in `e65f326`.
