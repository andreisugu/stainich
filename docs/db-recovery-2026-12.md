# The 2026-12-12 database truncation, and what was salvaged

`stainich-face-redetect.service` failed on 2026-12-12 with
`sqlite3.DatabaseError: database disk image is malformed`. Nothing else on the
host looked wrong: no ext4 errors, no I/O errors, no OOM kill in any log. The
database was truncating itself from the tail while every other signal said the
box was fine.

This is the evidence, the salvage, and the three changes that make the same
failure survivable.

## What the raw page scan found

The file was read directly, read-only, one 4 KB page at a time, because SQLite
itself refused to open it:

| | |
| --- | ---: |
| `db_size` committed, in page 1 and in the WAL | 614,040 pages |
| Last physical page present | 614,040 |
| Zero-filled pages | **309** |
| Pages spanned by them | 325, pages 613,695–614,019 |

The damaged pages were zeroes, not garbage, and they were the *last* pages of the
file: whole 4 KB pages, aligned, contiguous to EOF. A stray write scatters; this
does not. It is the shape of `pwrite`s that were acknowledged to SQLite and never
reached the platter, while the header in page 1 still promised a file of
614,040 pages.

## Four causes

1. **10 reboots in 5.5 hours.** The root filesystem is ext4 with `commit=30`, and
   `swapfile.swap` failed, leaving the host on 0 swap. A dirty page that is only
   committed on a 30-second timer needs that timer to fire; a box with no swap
   and ten hard reboots in an afternoon does not reliably get it.
2. **`stainich` was killed instead of closed.** Graceful shutdown timed out at
   20 s and the unit ended on `context deadline exceeded`. `http.Server` had no
   `BaseContext`, so in-flight requests and their writes were still running while
   the process was being taken down, and no checkpoint had a chance to run.
3. **`synchronous=NORMAL` with an unbounded WAL.** The WAL had grown to **162 MB,
   99.6% of it stale frames** that had never been checkpointed away. `NORMAL` is
   the mode that trusts the filesystem to still have the tail, and the tail was
   the largest part of the file's uncommitted state.
4. **A second write handle.** `stainich-face-redetect.service` opened the database
   again, as `root`. One SQLite file, two handles, two ideas of its state.

Separately, and worse for the service than for the file,
`stainich-clip-index.service` ran uncapped — `Nice=10`, no `CPUQuota` — every 2
hours and 10 minutes after boot, held the SQLite write lock for more than 20
minutes, and drove the load average to **4.01** on a 2-core host. The import and
rebuild timings in [`ml-parity.md`](ml-parity.md) were measured under that
contention, which is why several of them are wall-clock observations rather than
anything repeatable.

## What survived

The damage was confined to the tail of each of seven tables. Everything else
read back clean on the first pass, 38 core and CLIP tables in all:

| Table | Rows |
| --- | ---: |
| `assets` (including the 5 uploaded that day) | 221,314 |
| `asset_exif` | 221,313 |
| `asset_embeddings` | 221,027 |
| `clip_index` | 221,027 |
| `album_assets` | 9,704 |
| `albums` | 123 |
| `users`, `meta` and the rest | intact |

The CLIP half is the part that matters for this repository: the imported vectors
and the quantised index both came through complete, so nothing in
[`ml-parity.md`](ml-parity.md) had to be re-derived after the incident.

## The salvage

Path B: on the laptop, into a fresh database, copying only what verifies.

- The intact tables went across with one `ATTACH` and `INSERT ... SELECT` — fast,
  and no page of theirs was ever touched by the damaged region.
- The seven affected tables were bisected by rowid with `SELECT *` per probe: a
  half that reads is kept, a half that fails is split again, and a single row
  that will not read is skipped rather than guessed at.

| Recovered table | Rows recovered | Unreadable, skipped |
| --- | ---: | ---: |
| `people` | 13,149 | 0 |
| `asset_faces` | 117,100 | 109 |
| `asset_ocr` | 30,348 | 15 |
| `face_embeddings` | 16,273 | — |
| `face_landmarks` | 18,776 | — |
| `person_embeddings` | 7,739 | — |
| `jobs` | 141,032 | 127 |

Skip counts are recorded where the bisection reported one. `face_landmarks` lost
48 further rows to an orphan cleanup after recovery: they pointed at faces that
had themselves been skipped, and a landmark row without its face is worse than
no row.

`assets_fts` was then rebuilt canonically over the recovered text, OCR included —
221,314 rows. The bulk rebuild is the one place in this codebase that has silently
dropped a column before, so the row count was checked against `assets` rather
than trusted.

Verified on the result, before it replaced anything:

| Check | Result |
| --- | --- |
| Schema parity with a known-good copy | 46 tables, 89 indexes, 3 triggers |
| `PRAGMA foreign_key_check` | `[]` |
| `PRAGMA integrity_check` | `ok` |
| Size | 2331.1 MiB |
| SHA256 | `d60b683b…` |

The cold original is kept at
`/var/lib/stainich/quarantine-20261213/stainich.db` and is not to be written to. It
is the only remaining evidence of what the failure looked like, and the only way
to answer a question about a row the bisection skipped.

## Hardening

### In the binary

Commit `3a9761e`, `fix(store,serve): bound WAL durability/size and cancel
requests on shutdown`:

- `BaseContext` on `http.Server`, so `SIGTERM` cancels in-flight requests
  cleanly and the process stops its own writes instead of being killed with them
  in flight.
- The writer now runs `PRAGMA synchronous = FULL`. The cost is one flush per
  commit on a database that was already I/O-bound; the alternative is trusting a
  filesystem that had just demonstrated it could not be trusted.
- `PRAGMA journal_size_limit = 67108864` (64 MiB), so the WAL cannot grow to
  162 MB again with stale frames.
- A best-effort `PRAGMA wal_checkpoint(TRUNCATE)` in `Store.Close()`, which is
  what turns a clean shutdown into a small WAL rather than a recoverable one.

`BEGIN IMMEDIATE` for writer transactions (commit `8ead719`) belongs to the same
story from the other side: a writer can no longer take a read snapshot and then
fail to upgrade it, which is the failure that killed the first live import.

The space the recovered rows were wasting came later: the 141,032 `jobs` rows
from the salvage included 75,327 whose result JSON duplicated a table that
already held it, and pruning them is part of the reclaim recorded in
[`performance-and-security-audit.md`](performance-and-security-audit.md).

### In systemd on `freeVM`

Drop-ins rather than unit rewrites, applied to `stainich-clip-index`,
`stainich-backup` and `stainich-face-redetect`:

| Setting | Value | Why |
| --- | --- | --- |
| `CPUQuota` | `15%` | the rebuild is bounded work, not a reason to starve the API |
| `Nice` | `19` | background by default, not by accident |
| `IOSchedulingClass` | `idle` | its I/O must never outrank a request |
| `MemoryHigh` / `MemoryMax` | `180M` / `256M` (`stainich-clip-index`) | the index pass peaks well inside this |

`stainich-face-redetect` runs as `User=stainich` / `Group=stainich` instead of
`root`, so it no longer holds a second write handle as a different user.

The timer cadence was slowed, because every 2 hours is not what this library
needs from a pass that holds the writer for 20 minutes:

```
OnBootSec=1h
OnUnitActiveSec=12h
RandomizedDelaySec=15m
```

and `stainich-clip-index.timer` and `stainich-face-redetect.timer` are disabled for
as long as the external workers are stopped, so the host does not rebuild an
index nobody is feeding.

## What is still open

The failure was survivable because a laptop could hold a copy and take its time.
That route has a precondition nobody checked before it was needed: the salvage
reads the untouched tables out of the cold original, so it works only while the
original still opens as a block device's worth of readable pages. The hardening
above makes the incident unlikely and the WAL small. It does not replicate the
file, and it does not remove the assumption that a corrupt tail leaves the
headers — page 1, the schema, the b-trees above the damage — intact.
