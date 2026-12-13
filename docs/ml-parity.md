# Machine-learning parity with Immich

Smart search is the one feature where Stainich does not just store what Immich
stored — it depends on a *model* producing the same numbers, on the other side
of a network boundary, in a worker nobody versioned. This is the measured story
of that going wrong, what was done about it without touching the model, and the
gap that is left.

## The measurement that started this

Immich's own ML container (ViT-B-32__openai, the model Immich's `clip` worker
runs) was asked to embed one photo. That single vector was then compared against
the two things that claim to be the same vector:

| Compared against | Cosine |
| --- | ---: |
| Immich's stored `smart_search` vector for that asset | **0.9990** |
| The vector our `clip` worker had stored for that asset | **-0.0100** |

Two vectors of the same photo, from two workers meant to run the same model, are
orthogonal. Not "slightly off", not "quantisation noise": -0.01 is what you get
between two unrelated directions in 512 dimensions.

That number is the whole problem. Everything downstream of it — the float32
blobs in `asset_embeddings`, the quantised copy in `clip_index`, the ordering of
`POST /api/search/smart` — was built on 30,233 vectors that were not in CLIP
space at all. Smart search on this library was not a little worse than Immich's;
it was ranking noise, and the only reason it looked like it worked is that a
query with no usable embedding falls back to full-text search, which returns
*something*.

So those 30,233 rows are worthless, and they are not data to preserve. The
vectors Immich computed are data.

## Where the bad vectors come from

`workers/clip/worker.py` used to build ONNX sessions from
`Xenova/clip-vit-base-patch32`, and by default it loaded the **quantised**
encoder exports (`*_quantized.onnx`). Immich runs `ViT-B-32__openai` through
open_clip in torch. Same architecture family, different weights, different
preprocessing, different quantisation — and the result above.

The worker's defaults are now that same `ViT-B-32__openai` export for both
towers, so new embeddings are in Immich's space; §5 of `docs/release-todo.md`
carries what an existing deployment still has to rebuild.

This document does not fix the worker. It stops depending on it:

1. import the vectors Immich already computed, joined to our assets;
2. rebuild the smart-search index over them;
3. prove the ranking now comes from CLIP.

## The importer: `stainich import-ml`

Immich's `smart_search` table holds one 512-dim vector per asset, keyed by asset
id. Our database shares no ids with it — only checksums. So the export is a join
on the checksum, done once, in PostgreSQL:

```sql
COPY (SELECT encode(a.checksum, 'base64'), s.embedding::text
      FROM asset a JOIN smart_search s ON s."assetId" = a.id)
TO STDOUT WITH (FORMAT csv)
```

That produces 220,296 rows and 1.4 GB of text (pgvector's `[0.0054,0.0209,...]`
form, ~6.4 KB per row). Gzipped it is 625 MB, which is what crosses the network.

```sh
stainich import-ml --config /etc/stainich/config.yml --kind clip \
    --file /var/tmp/smart_search.csv.gz --replace
```

Contract:

- **Checksums, not ids.** Every row is resolved with
  `SELECT id, owner_id FROM assets WHERE checksum = ? AND deleted_at IS NULL`.
  A row whose checksum this database does not have, or whose asset is deleted,
  is counted and dropped — an embedding for a photo that did not survive the
  migration is worthless.
- **Nothing is buffered.** `encoding/csv` is read one record at a time with
  `ReuseRecord`, and the file is consumed through a gzip reader. Live memory is
  the current batch plus a 256 KB read buffer.
- **One transaction per batch** (`--batch`, default 500). A batch of 500 is about
  a megabyte of vectors; a batch of 5,000 measured 111 MB RSS on the server.
- **Idempotent.** An existing `asset_embeddings` row is left alone
  (`ON CONFLICT DO NOTHING`) unless `--replace` is given, in which case it is
  overwritten and counted as `replaced`.
- **A bad row is a counter, not a failure.** Wrong field count, wrong dimension,
  non-finite components, a zero-length direction, `null`: counted as `bad`, the
  run continues. Only an unreadable stream or a cancelled context stops it.
- **Vectors are strictly checked** (512 dims, finite, non-zero) because a
  mis-sized row would be written happily and then silently ignored by every
  ranking pass, and a NaN would poison the quantiser.
- **It survives the live service.** The import competes with the API for SQLite's
  single writer lock. A batch that loses it is retried with a doubling delay
  (250 ms to 5 s, ten attempts) and only a lost lock is retried — a real write
  error is reported immediately.
- **Reads stay out of the write transaction.** A transaction that reads first
  takes a WAL read snapshot, and upgrading that snapshot to a write while the
  service wrote anything in between fails at once with `SQLITE_BUSY`, because the
  busy handler is not consulted for a snapshot upgrade. The first live attempt
  died exactly that way, twenty seconds in. Checksum resolution therefore runs on
  the read pool and the transaction only writes.

No new dependency, no schema change, no goroutines, and the serving paths are
untouched: `import-ml` is a separate command that opens the same store.

## The import, measured

Before: `asset_embeddings` held 30,233 rows — 15.3% of the 198,175 images in the
library — and every one of them was in the wrong space.

The export was 220,296 rows and 1,404,897,246 bytes of vector text, 625 MB
gzipped. Importing it (`--batch 5000`, so a transaction is ~10 MB of vectors):

| | rows |
| --- | ---: |
| read from the file | 220,296 |
| matched a live asset by checksum | 220,242 |
| skipped, no live asset with that checksum | 54 |
| skipped, unparseable | 0 |
| new embeddings written | 190,736 |
| existing embeddings overwritten | 29,506 |

The run was **partial**, and those totals are reconciled rather than copied from
a single summary, because it took three passes:

| Pass | Rows | imported | replaced | unknown | How it ended |
| --- | ---: | ---: | ---: | ---: | --- |
| 1 | 1 - 165,000 | 145,578 | 19,385 | 37 | exit 1: a concurrent `clip-index` held the writer |
| 2, resumed | 165,001 - 220,296 | 45,158 | 10,121 | 17 | `EXIT=0`, its own summary |

Pass 1's counters died with its process; its row is derived from the final table
(220,242 matched minus pass 2's 55,279) and from the insert count (190,736 minus
45,158). The identity that closes the arithmetic: the 30,286 rows present before
the import, minus the 29,506 it overwrote, is exactly the 780 stale rows deleted
below. Resuming instead of restarting is not a detail — a restart re-reads and
re-writes the first 165,000 rows, which measured 27 minutes — so the resume
sliced the stream with `zcat ... | tail -n +165001` and took 197 s.

A snapshot taken between the passes therefore looks short, and that is what an
observer saw at 00:49: 175,864 rows in the table and `clip_index_state.indexed`
matching it, 44,378 rows short of the file. Those 44,378 were exactly pass 2's
45,158 inserts minus the 780 deletions. Coverage finished at 220,242.

Coverage at the time of writing, over the 221,309 live assets: **220,242 rows,
99.5%** — 197,174 of 198,175 images (99.5%) and 23,068 of 23,134 videos (99.7%,
Immich embeds a video frame). The 54 unmatched checksums are assets the old
database had dropped or edited; there is nothing to import for them. The 1,067
live assets with no vector are those 54's counterpart on our side: 780 that only
ever had a broken vector (deleted below) and 287 that never had one at all.

The 780 vectors left over from the broken worker — assets the export had no row
for — were deleted afterwards rather than kept as the only bad data in an
otherwise CLIP-space column:

```sql
DELETE FROM asset_embeddings WHERE updated_at < '2026-12-11T23:47';  -- 780
```

Re-running the import over the whole file, without `--replace`, is a measured
no-op: `rows 220296, imported 0, replaced 0, skippedExisting 220242,
skippedUnknown 54, bad 0` in 329.8 s, and the row count did not move.

### What it costs

Not the CPU, and not the code: the disk and the neighbour. Three things are
worth recording because each one cost a run.

1. **`SQLITE_BUSY` on the first attempt.** The first batch died twenty seconds
   in. A writer transaction that reads first takes a WAL read snapshot, and
   upgrading it to a write after the API wrote anything in between fails at once
   — the busy handler is not consulted for a snapshot upgrade. Resolution moved
   to the read pool; the transaction only writes.
2. **A concurrent `stainich clip-index` holds the writer for its whole assign
   pass.** One was started by another job at 00:17, trained its centroids
   read-only, then took the write lock for the assign transaction, and the
   import in flight lost it for longer than the 32 s the retry budget covers
   (ten attempts, 250 ms doubling to 5 s) and exited 1 with
   `store: writer busy`. Nothing was corrupted: batches are atomic, so the
   import was resumed from the next row with
   `zcat ... | tail -n +165001 | stainich import-ml --file -`. The lesson is
   operational: do not run a rebuild and an import on the same database, which
   is exactly why the rebuild pauses the queues.
3. **The host, not the importer.** On an idle copy of the database, 5,000 rows
   took 23.1 s with `--replace` at batch 500 and 15.9 s at batch 5000 — 4.6 and
   3.2 ms per vector. Live, the same work ran at 100-280 rows/s while the box
   reported 49-78% CPU steal and 32% I/O wait: it is a 2-core VM on a shared
   hypervisor, and a 2 KB blob per row into a 1.5 GB database is I/O, not
   arithmetic. The import took **27 m 32 s for 165,000 rows**, then 197 s for
   the remaining 55,296 — about 30 minutes of wall clock for the whole file,
   most of it waiting on the disk.

Peak RSS was 111 MB at `--batch 5000` and 38 MB at `--batch 500`; the batch, not
the file, is what the process holds.

## The index rebuild

`asset_embeddings` is the source of truth; `clip_index` is the quantised copy
smart search actually ranks. Importing 190k new vectors leaves the old index
covering 175,864 of them, so it is rebuilt with the job queues paused — the
rebuild holds SQLite's single writer for its whole assign pass, and a worker
completing a job in that window waits or fails:

```sh
curl -X PUT -H "x-api-key: $KEY" -H 'content-type: application/json' \
     -d '{"command":"pause"}' http://127.0.0.1:2283/api/jobs/smartSearch
/opt/stainich/bin/stainich clip-index --config /etc/stainich/config.yml --buckets 128 --quiet
```

Measured on the live 1.5 GB database:

| | before | after |
| --- | ---: | ---: |
| `clip_index` rows | 29,813 when this item started | 220,242 |
| buckets | 1,024 | 128 |
| rebuild wall clock | — | **478.05 s** (7 m 58 s) |
| rebuild peak RSS | — | 33,740 KB |

`clip index: 220242 vectors in 128 buckets of 512 dims, built 2026-12-12
01:22:02`. The queue was resumed afterwards, and the queued `clip` jobs were
dropped instead of resumed: every one of them existed because its asset had no
embedding, and after the import they all do. Re-running them would have written
the broken worker's vector over the imported one.

## Proof that the ranking is CLIP

Three queries, the same three an Immich client would type. The text half was
answered by Immich's own text tower through the documented worker API, because
our text encoder is part of what is broken: a query with no cached embedding
enqueues a `clip-text` job, and a one-shot reference worker claimed each job and
completed it with `ViT-B-32__openai`'s text embedding
(`POST /api/jobs/claim`, `POST /api/jobs/{id}/result`). The three vectors are
then cached in `clip_text_embeddings`, so every later search of the same phrase
is a cache hit.

The comparison is the API's ordered top-10 against the top-10 of an independent
exact cosine ranking over all 220,242 stored float32 vectors, computed by
streaming `asset_embeddings` in a separate process. Two serving paths were
measured, because the answer differs and the difference is the interesting part.

**1. The live path — the bucketed index (128 buckets, 8 probes):**

| Query | Overlap | Same order |
| --- | ---: | :---: |
| "a sunset over the sea" | 2 / 10 | no |
| "a plate of food" | 7 / 10 | no |
| "a person smiling" | 1 / 10 | no |

**2. The exhaustive path — every vector scored, no index:**

| Query | Overlap | Same order |
| --- | ---: | :---: |
| "a sunset over the sea" | **10 / 10** | two adjacent swaps (ranks 3-4, 6-7) |
| "a plate of food" | **10 / 10** | identical |
| "a person smiling" | **10 / 10** | identical |

That second table is the proof this item needed: with the same vectors, the
server's order *is* the cosine order. The ranking comes from CLIP.

It also proves it is not the text fallback. The three queries have no text hits
at all — `POST /api/search/metadata` returns 0, 1 and 0 assets for them, and
`POST /api/search/smart` returns ten — so the answers can only come from the
embedding path. And the vectors themselves are Immich's, not approximations of
them: three sampled checksums, our stored blob against the original pgvector
text, cosine **1.000000** each.

### Why the first table is short, and what a query costs

Two more measurements decide what can be done about it, and both were taken on
a copy of the live index on a laptop (2 cores, warm page cache) rather than on
the server, because the server was too loaded to measure anything on it.

**A query is I/O, not arithmetic.** The three phases of a smart search, at the
five queries, per query:

| probes | candidates | bytes read | read | int8 score | float32 rescore | total p95 | recall |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 8 | 3.8k-39.7k | 1.9-19.9 MB | 5-46 ms | 3-23 ms | 2 ms | 94 ms | 5.0/10 |
| 16 | 6.7k-83.7k | 3.4-41.9 MB | 12-84 ms | 6-40 ms | 2 ms | 226 ms | 6.4/10 |
| 32 | 38.5k-111k | 19.2-55.7 MB | 72-137 ms | 37-67 ms | 2 ms | 352 ms | 7.0/10 |
| 64 | 114k-153k | 57-76 MB | 252-269 ms | 129-130 ms | 3 ms | 470 ms | 7.6/10 |

The scan is 90% of the time and it reads 512 B per candidate. On this laptop it
is fast because the bytes come from RAM. On the server, the same query at eight
probes — 19.9 MB for "a dog" — took 3.9-7.9 s while quiet, and at sixteen probes
(32 MB) it exceeded 35 s at load 5: an effective **1-5 MB/s for this access
pattern**, against a 2 s p95 budget. A query may therefore read about **2-5 MB**,
and eight probes of 128 buckets already reads more than that for four of the
five queries.

**The recall bar is out of reach at any affordable coverage.** The rows above are
with renormalised centroids, i.e. already the better half of this item: even at
64 probes — half the library, 57-76 MB per query — the index returns 7.6 of the
10 exact neighbours. The misses are not near-ties that a flat score distribution
would excuse: at eight probes the missed neighbours hold exact ranks 1, 1, 2, 2,
3, 3, 3, 4…, meaning the query's *best* match is in a bucket the search never
entered. Bucket IVF on these embeddings does not just lose the tail, it loses
the head.

**A compact scan code does not rescue it either.** The obvious way to read fewer
bytes — a 64-byte random-projection signature per candidate, scanned first and
rescaled with float32 — was measured at the same probe counts: 0/50, 0/50 and
1/50 recall@10 at 8, 16 and 32 probes. Sixty-four int8 dimensions of a 512-dim
CLIP vector cannot separate neighbours whose cosine differs in the third decimal,
and the candidate pool it then rescales is the wrong 128.

So the honest statement is that **no parameter of this index meets both bars**:
eight probes reads 6 MB-20 MB and returns 5 of 10, and the coverage that returns
8 of 10 reads 4-14x the latency budget. Fixing it needs a different index
family — a graph index (HNSW) over the same int8 vectors would answer in a few
thousand candidate comparisons, i.e. about a megabyte, at recall near 1.0 — which
is a schema addition (`clip_graph`) and its own item, not a constant.

What was kept from this investigation, because both are free at query time or
nearly so:

- **renormalised centroids** (spherical k-means): the live centroids measured a
  mean norm of 103.9 of 127, every bucket mean drifted toward the direction the
  whole library shares. Renormalising them lifted recall at eight probes from
  4.2 to 5.0 of 10 with no change to the bytes read, and costs one 512-element
  pass per centroid per k-means round at build time.
- **exact float32 rescoring of the shortlist**: the quantised order agreed with
  float32 on only 7-9 of 10, and the answer users see is the order. It reads at
  most 128 vectors of 2 KB, 2 ms on the laptop.
- **the probe budget stays at eight** (sixteen on a 1024-bucket index, the same
  share of the library). Raising it was measured to cost 14-42 MB per query and
  return 6.4 of 10, which is not a trade worth making until the index family
  changes.

### The graph index, measured: latency yes, recall no

The bucket index was replaced in design by a navigable graph over the same int8
vectors (`clip_graph`, built by `stainich clip-graph`). It was built and measured
on a copy of the live index, on two cores, and **it does not ship**: it meets the
query budgets comfortably and misses the recall bar by a wide margin.

Build of 220,242 vectors, `m=8`, one sample layer of 1/8 the nodes:

| variant | build | peak RSS | recall@10 (5 queries) |
| --- | ---: | ---: | ---: |
| flat graph, one entry point | 42 s | 345 MB | 1.6/10 |
| flat graph, eight entry points | 94 s | 349 MB | 1.6/10 |
| two layers (sample layer 1/8) | 103 s | 349 MB | 2.8/10 |
| two layers + exact float32 rescoring | 103 s | 349 MB | **3.6/10** |
| two layers in mean-centred space | 113 s | 492 MB | 1.0/10 |

Per query the graph is what the latency budget asked for: **0.27-0.45 MB** read,
**477-797** distance comparisons, p95 **24 ms** on the laptop against a 1.5 MB
and few-thousand-comparison budget. It is 40x cheaper than a bucket probe and it
is *less* accurate: the bucket index with exact rescoring returns 5.0 of 10.

Two findings explain the failure, and they are the answer to "can this be tuned":

- **The graph works when neighbours are separable.** The same code returns 10 of
  10 on a synthetic library with cluster structure, and every node is reachable
  from the entry (4,000 of 4,000). The diversity heuristic in
  `clipGraphSelect` is what makes that true — keeping the eight *closest*
  neighbours instead collapses the graph to 19 reachable nodes out of 4,000.
- **On the real embeddings the neighbours are not separable at int8 precision.**
  Cosine gaps inside the top-10 are about 0.001; int8 quantisation is 1/127 ≈
  0.008. Even a full exhaustive int8 scan agrees with exact float32 on only 7-9
  of 10, so no structure built on int8 codes — graph, IVF, or a scan — can
  nominate the true top-10 reliably. The graph inherits that ceiling and adds
  its own local-minimum loss on top.

What that leaves as the cheapest configuration that *does* reach the bar, by the
same measurements: an exhaustive scan of the **int8 matrix held resident** in the
service (112 MB, 220k × 512 B) with exact rescoring of the top 128 candidates.
That is ~150 ms of CPU per query and no disk read after warm-up, and the
rescoring makes it exact among the candidates. The price is memory the service
does not have today: it runs at 186 MB of a 402 MB cap, and this adds 112 MB.
That is the trade to decide, not another index parameter.

### The resident matrix, measured, and it ships

The bar was 8 of 10 exact neighbours inside a 2 s p95 on a 951 MB box. Neither
index reached it (buckets 5.0, graph 3.6), so the scan stopped being an
approximation: the whole int8 library is held in the service and scored per
query, with the shortlist ordered by exact cosine. That is 107.5 MB of heap on a
service that was running at 186 MB of a 402,653,184-byte cap.

Guardrails, because 951 MB is not room to be generous:

- one allocation of `n*dims` bytes plus one of `n*36` bytes, sized from a `COUNT`
  first so filling it cannot temporarily double it, and loaded lazily on the
  first smart search — never at boot;
- if the load cannot be had, or the process is already too large for it, the
  query answers from the bucket index and one line says why;
- if resident RSS reaches **360 MB** (90% of the cap) the matrix is dropped,
  `FreeOSMemory` is called, and the resident path is disabled for the life of the
  process with the reason logged;
- one line on load: `smart search: resident int8 matrix 107.5 MB, 220242 vectors
  of 512 dims`.

Measured, on the live box unless stated:

| | resident matrix | bucket index (fallback) |
| --- | ---: | ---: |
| recall@10 against exact cosine, 5 queries | **49/50 (9.8)** | 26/50 (5.2) |
| per query, warm | 0.89-1.24 s | 42 ms p50, 139 ms p95 (laptop) |
| cold start, first query after a restart | **255 s** | 17-31 ms |
| current RSS after warm queries | 181-253 MB | 153 MB |
| peak RSS | **324.7 MB** of 402.7 MB | 153 MB |

Recall is measured against an exact float32 scan of the live database
(220,387 vectors at the time), not against the copy: 10, 10, 10, 9, 10 for the
five queries. Latency is the live API's total time over 30 requests at load 2.4;
the laptop copy, pinned to two cores, measured p50 64 ms and p95 68 ms.

Two things this did not solve, both measured:

1. **The cold start is 255 s.** The load reads 121 MB of `clip_index` at the
   1-5 MB/s this box manages, and while it runs the disk is saturated: three
   concurrent smart searches that fell back to the bucket index still took 15 s
   each. A `TryLock` keeps them from queueing on the loader, but not from the
   disk. Operationally, warm the service with one search after a restart before
   users arrive; structurally, the follow-up is to snapshot the matrix to a file
   at build time so the load is one sequential read instead of 220k rows.
2. **The peak is 324.7 MB against a 360 MB guardrail** — 36 MB of headroom, and
   the spike is the page cache the load itself creates on top of the 107.5 MB
   heap. The guardrail drops the matrix and falls back rather than approaching
   the cgroup cap, so the worst case is 5 of 10 recall for a while, not an OOM.

## The gap that is left

Three things, in the order they matter.

1. **Vectors written before the worker was fixed are still in the wrong space.**
   `workers/clip/worker.py` now defaults to `ViT-B-32__openai` for both towers,
   so `clip` jobs from here on land in Immich's space, but everything the old
   quantised encoder wrote (and every query it cached) matched Immich at -0.0100
   and cannot be told apart afterwards. A deployment that ran the old worker has
   to `DELETE FROM clip_text_embeddings` and rebuild the index once, which
   `docs/release-todo.md` §5 carries.

2. **Smart search now trades memory for recall, and the trade is live.** The
   resident matrix returns 9.8 of 10 exact neighbours at ~1 s per query and
   324.7 MB peak of a 402.7 MB cap, against the bucket index's 5.2 at 6-20 MB of
   reads per query. What is left is its 255 s cold start: the load reads 121 MB
   of `clip_index` at this box's disk speed and saturates the disk while it does.
   A file snapshot written by the build is the obvious next step.

3. **Cached query embeddings from the broken encoder.** `clip_text_embeddings`
   still holds every query it was asked before this work — 26 rows on this
   database, of which only the three proved here are known to be in CLIP space.
   They are cache entries, so the cheapest fix is
   `DELETE FROM clip_text_embeddings` once the worker is right, and
   `stainich clip-index` again so no quantised row outlives its vector.

What is *not* a gap any more: the image half. 220,242 of 221,309 live assets
(99.5%) now carry the vector Immich computed, and a full re-run of the importer
is a measured no-op.

## Final state (2026-12-12, overnight)

Everything above was measured before the worker was fixed. This is where it
ended, with the numbers that changed:

| What | Before this work | Now |
| --- | --- | --- |
| Image embeddings | 30,233, all outside CLIP space | 220,242 (99.5%), OpenAI CLIP space |
| Smart-search recall@10 | 5.2/10 (bucket index) | **9.8/10** (49/50), resident matrix |
| Query p95 | 2–15 s, timing out under load | 0.89–1.24 s at load 2.4 |
| Service RSS | 153 MB | 250 MB current, 262 MB peak, 402 MB cap |
| New upload | face job only | clip + ocr + face queued |
| Worker embedding vs reference | cosine −0.01 | **1.0000** on a fresh upload |

### The three faults that were not the model

1. **The worker used the wrong weights.** `tools/worker/stainich_worker.py` runs
   open_clip, and the launcher left its defaults at
   `ViT-B-32` / `laion2b_s34b_b79k`. The library and the reference are
   `ViT-B-32__openai`. Two spaces, hence the −0.01: every new vector was
   unrelated to the imported ones. The launcher now passes
   `--clip-model ViT-B-32 --clip-pretrained openai` to `clip`, `clipbf` and
   `clip-text` together, because the text half must share the space or queries
   match nothing.
2. **A worker result could be empty and still be accepted.** `CompleteJob`
   marked the job `done` without writing a row, so an asset could sit with no
   embedding while every counter said the queue was drained. It now refuses an
   empty result for the types that exist to produce one, leaving the claim to be
   retried on lease expiry.
3. **`database is locked (517)` was reported as a bad request.** The handler
   answered a bare 400 for three causes; the log now names the wrapped store
   error. The lock itself was real: the resident matrix read holds a snapshot
   long enough for a worker's completion to lose the writer race after the 5 s
   busy timeout, which is now 30 s.

### Still open, in the order they matter

- **Cold start, 255 s.** After any restart the first smart search waits while
  121 MB is read at this box's 1–5 MB/s. A file snapshot written by the build
  remains the fix.
- **Throughput, not correctness.** OCR and faces for a new upload queue behind
  a ~41,000-job backlog (FIFO), and the OpenAI-weighted worker is slower per
  image than the LAION one was. The pipeline is right; the laptop is the limit.
- **Clip-worker memory.** ~900 MB–1 GB peak per worker, which is why one aborted
  earlier. One worker, or an arena cap, is the cheap mitigation.
- **`clip_text_embeddings` cache.** Any query embedded by the old worker is
  cached in the wrong space; delete the table's rows and rebuild the index.

## The database underneath these numbers (2026-12-12/13)

None of this would have survived the weekend intact by luck: on 2026-12-12 the
live database opened as `database disk image is malformed`, with 309 zero-filled
pages in the last 325 of a file whose header still promised 614,040, and the
library was rebuilt from whatever a raw page scan could still read. Every table
this document measures — `asset_embeddings`, `clip_index`, `assets_fts` — came
through complete, so no figure above was re-derived. What did change is the
store: `synchronous=FULL`, a 64 MiB WAL limit, a truncated checkpoint on close,
and a shutdown path that cancels requests instead of being killed with them in
flight (`3a9761e`). The incident, its causes and the salvage are in
[`db-recovery-2026-12.md`](db-recovery-2026-12.md).
