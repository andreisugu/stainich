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
```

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
