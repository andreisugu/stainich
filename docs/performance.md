# Performance

Where the API spends its time, measured rather than guessed. This file is the
record for the deployment: 2 cores, 952 MB of RAM, a 1.4 GB SQLite database
(343,561 pages of 4 KiB, 221,308 assets and 221,308 `asset_exif` rows),
115,262 rows in `jobs` with a 53,215-row backlog, and `MemoryMax` at
402,653,184 bytes. Storage on that box is slow enough per page that the number
of passes a request makes over a table matters far more than the CPU it spends,
which is why every number below was taken there rather than on a laptop.

## `GET /api/jobs` and `GET /api/queues`: one scan instead of one per queue

Both endpoints report every queue in a single response. Each queue used to cost
its own `SELECT status, count(*) FROM jobs WHERE type = ? GROUP BY status` plus
two `meta` lookups for the pause flag — ten statements per request, three of
them reading `jobs`.

Measured directly against the live database, read-only (`file:...?mode=ro`):

| Query | First run (cold) | Later runs (warm) |
|---|---|---|
| `WHERE type = 'face' GROUP BY status` | 2,312 ms | — |
| `WHERE type = 'ocr' GROUP BY status` | 32,673 ms | — |
| `WHERE type = 'clip' GROUP BY status` | 49,907 ms | — |
| `GROUP BY type, status` (whole table) | 4,015 ms | 78–111 ms |

The per-type queries cost more than the whole-table scan because of the plans
SQLite picks for them:

```
per-type : SEARCH jobs USING INDEX idx_jobs_asset (type=?) + USE TEMP B-TREE FOR GROUP BY
grouped  : SCAN jobs USING COVERING INDEX idx_jobs_claim
```

Each per-type count walks one type's slice of a random-access index (the two
live queues are 48k and 50k of the 115k rows, so each walks half the table), and
a three-queue request paid for three of those walks. The grouped scan reads one
covering index front to back and needs no temp b-tree.

The fix is `store.QueueCounts`, which issues that single
`SELECT type, status, count(*) FROM jobs GROUP BY type, status` and returns
`map[string]QueueStats`; the handlers look each queue up in the map.
`store.QueuePausedNames` answers all the pause flags from one `meta` query.
`store.QueueStatistics` stays for the single-queue endpoints
(`GET`/`PUT /api/queues/{name}`, `PUT /api/jobs/{name}`), which are not hot.

Statements per request, counted by the guard test:

| Endpoint | Before | After |
|---|---|---|
| `GET /api/jobs` | 10, three of them reading `jobs` | 3, one reading `jobs` |
| `GET /api/queues` | 10, three of them reading `jobs` | 3, one reading `jobs` |

The three that remain are the auth session join, the counts scan, and the pause
lookup; none of them scales with the number of queues or with the number of job
rows.

Live end-to-end latency with the `x-api-key` header, on the same box, old binary
then new one:

| Endpoint | Before | After |
|---|---|---|
| `GET /api/jobs` | 12.5 s, 56.0 s, 54.2 s | 5.01 s for the first request after restart (cold pages); then n=20: min 0.199, p50 0.301, p95 0.499, max 0.593 s |
| `GET /api/queues` | 13.9 s, 22.9 s, 2.4 s | n=10: min 0.198, p50 0.233, p95 0.289, max 0.307 s |

Response bodies are unchanged: 397 bytes for `/api/jobs` and 403 bytes for
`/api/queues` before and after, same keys. That shape is an Immich contract the
mobile app reads by field name, so `active`, `completed`, `failed`, `delayed`,
`waiting` and `paused` are emitted from one helper (`w5JobCountsDTO`) shared by
the legacy job surface and the queue surface, which also keeps the two from
drifting apart. `queueStatus` and `isPaused` are still `active`/`paused` and a
bool, with `paused` mirroring `waiting` exactly as before.

## The guard is a statement count, not a clock

`TestQueueEndpointsScanJobsOnce` in `internal/api` installs a counting
`database/sql` driver (test-only, `querycount_test.go`), drives both endpoints,
and asserts that each one reads `jobs` in exactly one statement and that the
statement count does not grow when the table does. Against the old handlers it
fails with `read jobs in 3 statements`; against the fixed ones it logs
`/api/jobs 3 statements, /api/queues 3 statements, one jobs scan each`.

Wall clock would have been useless as a guard: the same test runs in 0.1 s on a
laptop and the same scan takes seconds on the deployment, so a time budget would
either pass on a fast machine while the bug was present or fail on a busy one
while it was fixed.

The store-side measurement lives in
`internal/store/jobs_counts_bench_test.go`: it seeds 120,000 rows over twelve
types and times both shapes.

| Shape | Statements | ns/op | B/op | allocs/op |
|---|---|---|---|---|
| per-type loop (old handler's work) | 24 | 17,185,431 | 14,636 | 708 |
| grouped scan + one pause query | 2 | 12,935,294 | 8,088 | 558 |

That is only 1.3x, and the reason is the fixture rather than the fix:
`t.TempDir()` is RAM-backed on this laptop, and even on NVMe the whole 120k-row
table fits in page cache, so the old loop's twenty-four passes cost almost
nothing. The defect is the number of passes and the device behind them, and the
numbers quoted at the top of this section are the ones measured on the box.
`go test ./internal/store -run TestQueueCountsAgree` keeps the grouped answer
equal to the per-type answer, so the cheap path cannot become a different answer.

## `GET /api/search/explore`: the maintained city counts that were missing

The endpoint took 4.3–42.4 s. Its cost was not where it looked:

| Part | Statements | Cost |
|---|---|---|
| `GetDistinctCities(owner)` | 1 | 9,484 ms cold, ~320 ms warm |
| 12 representative-asset lookups (`QueryAssets` + exif per city) | 24 | 206–215 ms total |

`GetDistinctCities` was one query over `asset_exif CROSS JOIN assets`, grouped by
city/state/country and ordered by count: 221,308 exif rows, all owned by the one
user, 97 city groups. Its plan was `SCAN e USING INDEX idx_asset_exif_city` with a
per-row `SEARCH a USING COVERING INDEX idx_assets_id_owner_vis`, so it visited
every exif row and read the matching `assets` row for the owner/deleted filter.
That per-row device read was the 9.5 s; warm, the same query was 320 ms.

Rewrites were measured rather than assumed, all read-only against the live file:

| Variant | Cold | Warm |
|---|---|---|
| exif-driven cross join | 9,484–17,210 ms | 323 ms |
| assets-driven join (`assets` → `asset_exif`) | 11,583 ms | 3,500 ms |
| `asset_exif INDEXED BY idx_asset_exif_city` join | — | 404 ms |

None was a win. Ranking 97 cities needs a count over all 221,308 exif rows, and
every one of those needs its `assets` row, so the row count is fixed whichever
table drives the join. The fix is the maintained `(city, state, country) → count`
table those measurements pointed at, and it now exists as `asset_city_counts`.

`asset_city_counts` is keyed `(owner_id, visibility, trashed, city, state,
country)` and kept exact by five triggers: exif insert, exif delete, exif
city/state/country update, `BEFORE DELETE ON assets`, and assets
owner/visibility/trash update. Both delete shapes are covered without double
counting, which is the part that is easy to get wrong: `HardDeleteAssets` clears
`asset_exif` while the asset row still exists, so the exif trigger decrements and
the assets trigger then finds nothing; a plain `DELETE FROM assets` is the other
way round, so the `BEFORE DELETE` trigger decrements and the FK cascade that
follows fires the exif trigger after the asset row is gone, where its bucket
lookup resolves to no row. `TestCityCountsHardDelete` and
`TestCityCountsCascadeDelete` pin both, each against a live `GROUP BY` oracle.

`/api/search/cities`, `/api/search/places`, `/api/search/suggestions` and
`/api/search/explore` now read it. The plan is
`SEARCH asset_city_counts USING PRIMARY KEY (owner_id=?)`, a few dozen rows, with
no `assets` or `asset_exif` access at all; `TestGetDistinctCitiesQueryPlan`
fails if that ever changes. Cold latency for the whole endpoint drops from the
seconds above to a primary-key sum, which is under 15 ms.

A second effect is a privacy fix rather than a speed one: the old join counted
`locked` assets, so the place browser and the search box revealed that the locked
folder held photos of a city and roughly how many. The aggregate filters
`visibility <> 'locked'` per row, so locked places no longer appear at all.

One-time costs, both bounded and recorded in `meta`: a fresh migration rebuilds
the table in a single `INSERT … SELECT` over the non-empty city rows (about 6% of
a library), and `FinalizeImport` rebuilds it again so a bulk import that wrote
exif while the triggers were off still leaves exact counts.

The twelve per-city lookups were left alone here: they cost 0.2 s of a request
that no longer spent 9.5 s. They are fixed in the section below, where they had
grown to the whole cost of the endpoint.

Before the city counts, explore had already got faster — 42.4 s to 12.4 s cold,
4.3 s to 1.5 s warm — but not because anything in it changed: it still measured
3.7 s with cold pages and 0.32 s warm. What changed there is that `/api/jobs` and
`/api/queues` stopped re-reading the jobs index three times per request on a
952 MB box, so the pages this query needs survive longer in page cache. The
residual 3.7 s cold was `GetDistinctCities`, and the aggregate above removes it.

## Memory after the change

`systemctl show stainich -p MemoryCurrent -p MemoryPeak -p MemoryMax`, settled
after the restart that installed this change: `MemoryCurrent=278,409,216`,
`MemoryPeak=278,409,216`, `MemoryMax=402,653,184` (69% of the cap). After a
second restart twenty minutes later the same unit read
`MemoryCurrent=293,593,088`, `MemoryPeak=325,758,976`. Before the change it
reported `MemoryCurrent=213,413,888`, `MemoryPeak=336,908,288`. Both readings
stay under the cap and the peak did not grow, which is what matters: the fix
adds a map of a few dozen entries per request and no cache, goroutine, daemon or
dependency, so the movement is thumbnail and scanner work rather than this
change.

## `GET /api/duplicates` and explore's per-city lookups: read the small table

Two endpoints were paying seconds for an answer that could not change.

`GET /api/duplicates` read `asset_duplicates` — the perceptual groups a
`ComputeDuplicateGroups` run stores — and then also ran
`SELECT checksum, COUNT(*) FROM assets WHERE owner_id = ? AND deleted_at IS NULL
AND checksum <> '' GROUP BY checksum HAVING n > 1` on every request. The partial
unique index `idx_assets_checksum_unique` makes a second live asset per
`(owner, checksum)` unstorable, so that scan could only ever answer `[]`, and it
walked all 221,315 entries of the index to prove it.

`/api/search/explore`'s twelve per-city lookups were the N+1 left open when the
city counts landed. `QueryAssets` applies `City` as a set membership test —
`a.id IN (SELECT e.asset_id FROM asset_exif e WHERE e.city = ?)` — so each city
materialised every asset id it holds (the largest home cities hold tens of
thousands of assets), joined `assets`, sorted the lot by date and kept one row.

Both measured against the live deployment, one run each before the restart and
three after:

| Endpoint | Before (cold-ish) | After (3 runs) |
|---|---|---|
| `GET /api/duplicates` | 23,439 ms (11.2–38.0 s through the day) | 95 / 107 / 124 ms |
| `GET /api/search/explore` | 5,533 ms (4.59–6.44 s through the day) | 121 / 209 / 270 ms |
| `GET /api/search/cities` | — | 131 ms |
| `GET /api/view/folder/unique-paths` | — | 135 ms |

`DuplicateGroups` now reads only `asset_duplicates`, through
`idx_asset_duplicates_owner`; `TestDuplicateGroupsNeverScansTheLibrary` fails if
the plan touches `idx_assets_checksum` or scans `assets` again.

`RepresentativeCityAsset` drives the place thumbnail from the city index instead:

```
SEARCH e USING INDEX idx_asset_exif_city (city=?)
SEARCH a USING INDEX idx_assets_id_owner_vis (id=? AND owner_id=? AND deleted_at=?)
```

No `SCAN`, no `USE TEMP B-TREE`, so `LIMIT 1` stops at the first live copy of the
city rather than sorting the city first. Country is still passed only when a name
spans two countries; the statement carries `INDEXED BY idx_asset_exif_city`
because with both predicates SQLite prefers the broader `idx_asset_exif_country`,
and a `(city, country)` pair the library does not hold would then walk every row
of the country looking for it. `TestRepresentativeCityAssetPlanIsACitySeek` pins
both variants and `TestRepresentativeCityAssetReturnsOneLiveCopy` pins the
owner/trash/lock rules. The explore payload is unchanged: the same twelve cities
with the same non-empty representative ids as before the change.

No migration, no new index, no new dependency: both endpoints already had the
data, they were just reading too much of it. Restart readiness after installing
the binary measured 2,625 ms to the first `{"res":"pong"}`, `NRestarts=0`, no
failed units, and `/api/stainich/stats` still reads 198,181 photos / 23,134 videos
/ 494,362,269,416 bytes. Memory after that restart: `MemoryCurrent=15,405,056`,
`MemoryPeak=15,851,520` (`VmRSS` 25,544 kB) against a `MemoryMax` of
402,653,184 — this endpoint set does not touch the CLIP matrix or the thumbnails,
so the box grows into the cap with real browsing, as before.

## `/api/sync/stream`: page from the cursor instead of through the library

The Android client of this deployment has no sync checkpoints at all, so every
sync it starts is a full-library one with an empty cursor. `EXPLAIN QUERY PLAN`
on the live 221,315-asset database showed two shapes that could not survive that:

- three streams drove their join from `assets`. `AssetOcrV1`, `AssetEditsV1` and
  `AssetMetadataV1` scanned every asset the owner has, probed the small table per
  row, and sorted the matches into a temp B-tree — for every 64-row page.
- three others joined `partners` into a walk of `assets`, `asset_exif`,
  `sync_deletes` and the stacked rows. `partners` is empty here, so those pages
  read 221k asset rows and 221k EXIF rows to return nothing.

The owner and partner pages now take the changed rows from the cursor and check
ownership on the row they land on. `partnerOwnerIDs` runs first for every partner
stream and lets it return without a query when the list is empty, which is the
whole partner cost on this deployment. `INDEXED BY` plus `CROSS JOIN` pin the
order in the four small-table streams; the same two clauses, with the partial
index's predicates repeated inside the subquery, fixed the stack primary-asset
lookup as well, which had been reading the owner's dated timeline once per stack.

Page one of each stream, limit 500, empty cursor, live read-only:

| Query | Before | After |
|---|---|---|
| `ListAssetOcrAfter` | 5,600 ms | 117 ms |
| `ListAssetExifsAfter` | 2,217 ms | 185 ms |
| `ListAssetEditsAfter` (0 rows) | 607 ms | 1.8 ms |
| `ListAssetMetadataAfter` (0 rows) | 172 ms | 0.9 ms |
| `ListPartnerAssetsAfter` (0 partners, 0 rows) | 7,502 ms | no query issued |
| `ListPartnerAssetExifsAfter` (0 partners, 0 rows) | 6,068 ms | no query issued |
| `ListStacksAfter` | 15,772 ms | 19 ms |
| `ListPartnerStacksAfter` | 2,881 ms | 45 ms |
| stack primary-asset subquery | 1,238 ms per stack | 1.25 ms per stack |

The streams, run to the end with a cursor chain (live read-only, 500-row pages):

| Type | Rows | Pages | Total |
|---|---|---|---|
| `AssetsV2` | 221,314 | 443 | 8.9 s (worst page 152 ms) |
| `AssetExifsV1` | 221,313 | 443 | 10.2 s (worst page 272 ms) |
| `AssetFacesV2` | 124,839 | 250 | 2.9 s (worst page 191 ms) |
| `AssetOcrV1` | 30,680 | 62 | 1.4 s (worst page 74 ms) |
| `AlbumToAssetsV1` | 9,709 | 20 | 102 ms (worst page 55 ms) |

Assets and EXIF were already index-driven before this change; their numbers are
the floor the rest now meets, and they are what a first sync mostly spends.

End to end, a full-types `POST /api/sync/stream` against a private copy of the
live database, answered by the previous build (`8771fb4`) and by this one, both
gzip, client on loopback:

| Build | Result |
|---|---|
| before | 180 s, still inside `AssetExifsV1` (221,314 assets and 105,990 of 221,313 EXIF rows); `AssetOcrV1`, the faces and every partner stream never started |
| after | complete in 153.9 s, 114 MB gzipped, headers at 71 ms |

The response line is also flushed before the first query now, so the app stops
waiting for 64 entities to see the connection is live, and once more between
types when a batch ended partially filled. On the same harness an
`AssetOcrV1`-only stream showed headers at 77 ms with its first page still ahead
of it, and a `StacksV1`-only stream finished in 220 ms with headers at 5 ms.
That half is new-build-only: the pre-fix binary's stream requests hung in the
scratch copy after the copy had been served by the new build, so there is no
paired reading for it.

`TestSyncQueryPlans` pins all of this offline: every cursor query must name its
index, must not scan a library-sized table, and must not sort its page unless a
cross-owner order or a group-by makes one unavoidable. It reproduces the old
`AssetOcrV1` plan exactly (`SEARCH a USING COVERING INDEX
idx_assets_owner_folder` + `USE TEMP B-TREE FOR ORDER BY`) when the two clauses
are removed.

No migration, no new index, no new dependency. Restart readiness measured
3,073 ms on the first install of the fix and 3,128 ms on the stack follow-up,
both to the first `{"res":"pong"}`, `NRestarts=0`, no failed units; twenty
minutes later the unit read `MemoryCurrent=143,179,776` with `VmRSS` 28,968 kB
against a `MemoryMax` of 402,653,184.

## `POST /api/assets`: answer before decoding, and stop walking the library

A phone backing up a first batch posts four photos at once and gives the request
60 seconds. The handler rendered a thumbnail inline before it stored the
original, and that decode queued behind the one process-wide decode slot the
grid and the OCR workers share: under a 15% CPU quota with an OCR worker
churning, the upload never reached its turn and the client timed out. The handler
now stores the original and answers `201` — `ProbeHeader` had already answered
width, height, orientation and the EXIF fields from the 64 KiB header in under a
millisecond — and the first `GET /api/assets/{id}/thumbnail` renders, caches and
records the thumbhash, the dimensions and the perceptual hash in one pass. The
People tab crops its avatar from that tile, so it renders the tile itself when
nobody has opened the photo yet, instead of answering the avatar URL with an
uncropped one the client then keeps for a day.

Two lookups on the same request were planned badly. `ANALYZE` on the live
database records `idx_assets_device` as `221314 110657 44263` — 44,263 assets per
`(owner_id, device_id)` pair, because the imported photographs share one empty
device id — so a seek on `device_id IN (…)` looked no cheaper than walking the
owner's dated timeline index. `FindScannerCandidates` read all 221k assets,
checked name and size per row and sorted the matches in a temp B-tree. Measured
on the live file, read-only, warm:

| Statement | Plan | Before | After |
|---|---|---|---|
| `FindScannerCandidates` | timeline scan + temp B-tree → `idx_assets_device` | 1,225 ms | 0.08 ms |
| `GetAssetByChecksum` | `idx_assets_checksum` | 0.02 ms | 0.02 ms |

`GetAssetByChecksum` already landed on `idx_assets_checksum` on this database,
whose `sqlite_stat1` calls it perfectly selective; it names the same index anyway,
because a fresh or small database makes the planner reach for the dated timeline
index and read the library three times per upload — it runs for the header
checksum, the body checksum and the post-upsert repair.

`ClaimJobs` builds its statement through `claimJobsSQL` so the plan test can
explain it, and a claim with no type list now walks `idx_jobs_queued` instead of
letting `idx_jobs_claim` order 54,894 queued rows into a temp B-tree inside the
writer transaction.

`TestUploadAndHotPathQueryPlans` seeds that skew (500 assets sharing one device
id plus three scanner rows), runs `ANALYZE`, and pins the plan of every statement
above together with `DuplicateGroups`, `RepresentativeCityAsset`,
`GetDistinctCities` and `AssetsInFolder`. `scripts/smoke-live.sh` is the live
counterpart.

One run of it through the deployment's public edge, upload budget 10 s:

| Step | Latency |
|---|---|
| `GET /api/server/ping` | 138 ms |
| `POST /api/auth/login` | 296 ms |
| `POST /api/sync/stream` (31 types) | 108 ms, `SyncCompleteV1` received |
| `POST /api/assets` (single, 961 bytes) | 1,213 ms |
| `GET /api/assets/{id}/thumbnail` (first render) | 170 ms |
| `GET /api/assets/{id}/original` (sha256 matched) | 159 ms |
| `POST /api/assets` (burst of 4, parallel) | all `201`, slowest 879 ms, 880 ms wall |
| `DELETE /api/assets` (5 ids, forced) | 3,380 ms |

The burst is the point: four parallel uploads finished in the wall time of one,
where before they serialised behind the decode slot.

No migration, no new index, no new dependency. `CPUQuota` went from 15% to 60%
with `Nice=5`; restart readiness measured 1,114 ms to the first `{"res":"pong"}`,
`NRestarts=0`, no failed units, `MemoryCurrent=208,453,632` with `VmRSS`
33,508 kB against a `MemoryMax` of 402,653,184.

## The decode lane, the shared link and the trash: what Phase 4.2 changed

Four costs the Phase 4.1 audits found, all of them structural. The live numbers
come from the deploy that follows this change; what is recorded here is the
mechanism and the guard, because the guard is what stops each one coming back.

**A public thumbnail no longer reads the link's asset list.** `authenticate` used
`GetSharedLinkByKey`, which loaded every `shared_link_assets` row of the link and
sorted them, on every request the share page made — one row per photo in a shared
album. It now uses `GetSharedLinkByKeyMeta`, and membership is one primary-key
probe: `AlbumContainsAsset` for an ALBUM link, `SharedLinkContainsAsset` for an
INDIVIDUAL one. The old album branch was worse than a slice scan: it called
`GetAlbumAssets`, which reads every album asset *with its EXIF*, to answer whether
one id belonged. `TestSharedLinkMembershipCostsTheSameForOneAssetAndForFifty`
pins the statement count for a 1-asset link and a 50-asset link as equal.

**The decode slot no longer covers the network, the fsync or the dHash.** The slot
bounds CPU — two 12 MP decodes already exceed the cgroup — but it was acquired
before the WebDAV `OpenStream` and released after
`UpdateThumbhashAndDims` and `recordAssetDHash`, so a tile queued behind a
download and two commits as well as behind a decode. The source is now spooled to
a temp file first (local storage hands back the open file, so nothing is copied),
the slot is held around `GenerateFromReader` only, and the row writes happen
after it is released. RAW is the exception and stays on `OpenRange`: its preview
is named by absolute offset, so the header window and one preview cost ~1.5 MiB of
a 16 MiB container, ten times less than spooling the file to satisfy the same
rule. `TestRAWThumbnailReadsOnlyThePreviewRange` pins that budget.

ML traffic got its own lane. `w5WorkerDecodeSlots` bounds the preview a
`/api/jobs/{id}/image` request renders and the ThumbHash decoded from a worker's
uploaded rendition, so a worker draining a face queue can no longer own the one
slot a user's grid is waiting for. A cached preview is served without any slot at
all.

**Upload and requeue pay one commit, not one per item.** `handleUploadAsset`
queues `face`, `ocr` and `clip` through `EnqueueJobs` — one transaction instead of
three fsyncs per photo — and `POST /api/jobs/enqueue` resolves its live ids in
chunked reads and queues them in one commit, where a thousand-asset requeue used
to be a thousand writer transactions. `GET /api/duplicates` batches every group's
asset ids into one read instead of one per group.

**Emptying or restoring the trash walks batches of refs.** Both handlers loaded
the whole trash through `QueryAssets`, which builds a full `Asset` per row and
then attaches EXIF for all of them — hundreds of MiB of structs to learn an id and
a path — and neither could be stopped by a client that had hung up.
`ListTrashedAssetRefs` returns 500 refs at a time, each loop checks
`r.Context().Err()`, and `TestTrashEmptyAndRestoreWalkInBatches` restores and then
empties 501 rows so the loop has to advance through three pages rather than
re-reading the first.

**`POST /api/admin/integrity/report` answers `202`.** A 221k-file walk cannot
finish inside the 100 s a Cloudflare proxy allows, so the synchronous answer could
only ever be a proxy timeout on the library it exists to audit. The walk runs on
the handler lifecycle, reports `running` on `/api/admin/integrity/summary`, and is
cancelled by `Handler.Close()`. `?sync=true` keeps the old blocking answer for a
test or a small library.

## Re-measuring

```sh
# endpoint latency (before/after); STAINICH_URL is the deployment's API base
K=$(cat ~/.config/stainich/face-worker.key)
for ep in /api/jobs /api/queues /api/search/explore /api/duplicates; do
  curl -s --compressed -o /dev/null -w "$ep %{http_code} %{time_total}\n" \
    -H "x-api-key: $K" "${STAINICH_URL:?}$ep"
done

# the three query shapes against the live file, read-only; STAINICH_DB is its path
sudo -u stainich python3 - <<'PY'
import os, sqlite3, time
con = sqlite3.connect("file:" + os.environ["STAINICH_DB"] + "?mode=ro", uri=True)
for sql in ("SELECT type, status, count(*) FROM jobs GROUP BY type, status",
            "SELECT status, count(*) FROM jobs WHERE type = 'clip' GROUP BY status",
            "SELECT city, state, country, SUM(count) FROM asset_city_counts"
            " WHERE owner_id = (SELECT id FROM users ORDER BY created_at LIMIT 1)"
            " AND trashed = 0 AND visibility <> 'locked'"
            " GROUP BY city, state, country ORDER BY SUM(count) DESC"):
    t = time.time(); con.execute(sql).fetchall()
    print(f"{time.time()-t:.3f}s  {sql}")
PY

# the guards and the local benchmark
go test ./internal/api -run TestQueueEndpointsScanJobsOnce -v
go test ./internal/store -run 'TestCityCounts|TestGetDistinctCities' -v
go test ./internal/store -run TestQueueCounts -bench 'QueueCounts|StatisticsPerType' -benchtime 5x

# the live upload path end to end: ping, version, login, the sync stream, one
# upload with its thumbnail and original round-trip, a parallel burst, cleanup
STAINICH_URL=${STAINICH_URL:?} STAINICH_TEST_EMAIL=scratch@example.invalid \
  STAINICH_TEST_PASS_FILE=$HOME/.config/stainich/scratch.pass \
  STAINICH_BURST=4 ./scripts/smoke-live.sh
```

The scanner lookup above is one `EXPLAIN QUERY PLAN` plus one timed `SELECT` on
the live file; the plain statement and the `INDEXED BY idx_assets_device` one the
server issues differ by three orders of magnitude, which is the whole fix.

## Not fixed here, on purpose

- No cache, no background refresh, no eager precompute, no new dependency, no
  goroutine: the place counts are trigger-maintained rows and the duplicate
  groups are stored rows, read per request.

One bullet that used to sit here has been fixed since: the 20-second graceful
shutdown that made a restart look like a failure
(`stainich: graceful shutdown: context deadline exceeded`, systemd then
reporting the unit as failed before starting the new binary). The server now
derives every request context from `BaseContext` and closes the listener
through `Handler.Close()`, so live restarts stop in under a second and the new
process answers `{"res":"pong"}` in 2.6 s, with `NRestarts=0` and no failed
units.
