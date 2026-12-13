# Release TODO

Deferred work that must be settled before Stainich is published. Nothing here
blocks development; each item is a decision already made, with the mechanical
steps left to run.

## 1. Module path: moved to `github.com/andreisugu/stainich`

**Done.** The module directive and every Go file that imported the old path now
use `github.com/andreisugu/stainich`. The project was developed and deployed as
**PicLite** before publishing, so the path has moved twice: `chaonius/piclite`
while it was private, `github.com/andreisugu/piclite` when the repository was
published, and `github.com/andreisugu/stainich` on the rename. Each move was one
commit with no behaviour change, from the steps this section used to carry:

```sh
go mod edit -module github.com/andreisugu/stainich
grep -rl 'github.com/andreisugu/piclite' --include='*.go' . \
  | xargs sed -i 's|github.com/andreisugu/piclite|github.com/andreisugu/stainich|g'
go mod tidy                    # with GOFLAGS=-tags=vthumb, or the modules prune
gofmt -s -l cmd internal       # empty
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test ./...
go test ./internal/releasecheck -run TestNoDeploymentIdentifiers
```

`grep -rn 'github.com/andreisugu/piclite' --include='*.go' .` prints nothing;
`go mod tidy` changed no dependency line, and `go.sum` is byte-identical. CI
needed no edit, because every workflow path is relative.

The cost was smaller than the first move predicted. Going from `chaonius/piclite`
to `github.com/andreisugu/piclite` grew the tagged `linux/amd64` build 20,480
bytes (14,282,936 -> 14,303,416). The rename to Stainich moved it by zero: the
three builds still measure 13,893,816 bytes untagged `linux/amd64` (13.25 MiB),
14,643,384 tagged `linux/amd64` (13.97 MiB) and 13,697,208 tagged `linux/arm64`
(13.06 MiB), byte for byte the figures `README.md` recorded before the rename.
The extra byte per import path in the symbol table fits inside the section
padding the linker already emits.

`docs/` still names the old paths on purpose in this section and in the
migration notes: they record what changed. The product tree (Go sources,
`go.mod`, the CLI, the units, the workers) carries the old name only in the
compatibility fallbacks listed in
[`migration-neutral-defaults.md`](migration-neutral-defaults.md).

## 2. Decisions recorded

**Licence: AGPL-3.0.** `LICENSE` is the unmodified GNU Affero General Public
License version 3 text as published by the Free Software Foundation:

- source: `https://www.gnu.org/licenses/agpl-3.0.txt`, fetched once on
  2026-12-09;
- 34,523 bytes, 661 lines;
- SHA-256 `0d96a4ff68ad6d4b6f1f30f713b18d5184912ba8dd389f86aa7710db079abcb0`;
- title and version verified before commit: "GNU AFFERO GENERAL PUBLIC LICENSE",
  "Version 3, 19 November 2007".

Do not edit the file. If it is ever re-fetched, compare the hash above and
replace this note only if the upstream text genuinely changed.

## 4. Format and extension gaps (deferred)

The measured list lives in [`format-parity.md`](format-parity.md); this is the
backlog derived from it, ordered by files affected.

The unattended parity run works this list in **cost order**, not the order the
bullets appear: FLV, video rotation, HEVC, XMP write-back, then the long tail
(VP8/VP9, `.mts`, `.avi`, RAW). Cheap diffs with no new dependency land first and
prove the loop, and decoder work stays behind them because a mistake there is a
per-asset crash path rather than a missing feature. Cost is weighed against
*files affected*, which is why HEVC was put ahead of the container tail: it hides
inside the `.mp4` files that are 22,907 of the 23,134 videos, while `.webm` is 39
files, `.mts` 51 and `.avi` 41, counted on 2026-12-11. That placement rested on an
untested guess — the guess was that a third of the library was HEVC. The census
of 2026-12-11 says 0.82%, 190 of 23,134, and HEVC is now settled below rather
than waiting to be built. XMP write-back is settled there too, on the same day,
and the long tail is what is left.

- [x] **HEVC video thumbnails. Measured 2026-12-11, not built.** The census is
  in [`format-parity.md`](format-parity.md): 0.82% of the live videos are HEVC,
  190 of 23,134, 90% interval 0.28-1.62%, from 140 typed assets and 10.8 MiB of
  ranged reads. None of the sample below 10 MB was HEVC (one 5.9 MB
  counterexample is known); the share is 2.5% of 10-100 MB and
  30% of the 324 files over 100 MB, so a decoder would be reached almost only by
  the files whose keyframe is most expensive to read. Under the 2% gate that is
  a no, and the 1.5 MB of binary it would add buys nothing the library can see.
  The path if it is ever revisited is unchanged and narrow: `gen2brain/h265`
  added to `internal/vthumb` the same way H.264 was, one keyframe through the
  low-level decoder and never the buffered reader (106-149 MB peak against 12 MB
  and 24 ms for a single IDR), behind the `vthumb` tag, with the picture size
  checked against the parsed dimensions before anything is allocated. The
  reopening trigger is not a code change but a library change: camera originals
  landing in the 10-100 MB stratum at iPhone rates. HEIC/HEIF stills are a
  separate question and still zero files.
- [x] **XMP sidecars: write-back.** Done 2026-12-11: a description, rating or
  GPS edit writes one packet to `<original path>.xmp`, and the permanent-delete
  path deletes that packet, both behind `sidecar_write_back`, which ships off.
  Numbers in [`format-parity.md`](format-parity.md). Nothing wrote a packet back
  before this, so a description edited in Stainich never reached a `.xmp` and no
  `.xmp` was ever created; the import half landed on 2026-12-11 and is the half
  that loses data when it is missing. Neither cost turned out to be real. `PUT`
  is idempotent, so no `stat` is needed — the packet goes out in one request
  (through `PutStreamExisting`, because the original's directory already exists
  and the collection walk cost five extra `MKCOL`s), and
  only when description, rating or GPS actually changed. The orphan pile cannot
  form either: the permanent-delete path already knows the path, so it issues one
  `DELETE` for the same derived path and treats `404` as success, and no packet
  outlives its asset. The flag defaults to off, because the storage holds no
  `.xmp` at all (0 rows, measured 2026-12-11) and 3,260 of 221,309 assets carry a
  description, so with the flag off the cost is exactly zero. Note what this is
  for: Immich's mobile flow sends the packet as an upload part, which the import
  half already reads, so write-back serves external tools and other servers, not
  Stainich itself.
- [x] **FLV.** Done 2026-12-11: the H.264 guard accepts FLV and the serving
  path admits `video/x-flv`; numbers in [`format-parity.md`](format-parity.md).
- **VP8/VP9 for WebM.** Container support is already there via Matroska; the
  decoder is not.
- [x] **Video rotation.** Done 2026-12-11: the `tkhd` display matrix is parsed
  off the existing `ReaderAt` and a clean 0/90/180/270 quarter turn is applied to
  the decoded keyframe; anything tilted, scaled or mirrored stays as coded.
  Numbers in [`format-parity.md`](format-parity.md).
- **MPO, JPEG 2000, PSD, `.raw`, `.rw2`** are accepted by Immich and not
  advertised here. RAW needs libraw-class decoding, which a `CGO_ENABLED=0`
  binary cannot carry.

Explicitly not planned: transcoding/HLS, motion-photo splitting, and
browser-side HEIC conversion. Those are the three things that would otherwise
justify an ffmpeg dependency, and each was declined on purpose.

## 3. Before the first public tag

- [x] Pick the hosting location and add the remote, then push `main`. The
  repository is public at `https://github.com/andreisugu/stainich`, `origin`
  points at it and `main` is pushed.
- [x] Tag the release and state the supported Immich app version in the notes. The
  API target is 3.4.2; the conformance test is the evidence. **Tagged:** `v0.1.0`
  on 2026-12-13. The published notes describe the artifacts and how to pick a
  target but do not name 3.4.2, so that half of the item still has to be added to
  the release copy when the notes are next touched; `README.md` is the record
  until then.
- [x] Build and publish `linux/amd64` and `linux/arm64` binaries with checksums, or
  say explicitly that only source is published. **Done:** the `v0.1.0` release
  carries 18 archives plus `SHA256SUMS.txt` — `linux`
  `amd64`/`arm64`/`armv7`/`armv6`/`riscv64`, `darwin` `arm64`/`amd64`, `freebsd`
  `amd64` and `windows` `amd64`, each published twice, with and without
  `-tags vthumb`.
- [x] Re-read `README.md` for claims that have aged: sizes, the pre-release banner,
  the supported app version. **Done** for `v0.1.0`: the banner says early release
  and points at the tag, and the sizes were re-measured on the tagged tree —
  13,951,160 bytes untagged and 14,704,824 bytes with `-tags vthumb` on
  `linux/amd64`, 13,697,208 bytes on `linux/arm64`.
- [x] Enable private vulnerability reporting on the repository, as `SECURITY.md`
  assumes it.
- Publish only after `go test ./internal/releasecheck` is green on the exact
  tree being pushed. It now walks 231 product files instead of the 181 the
  original scan covered: `.py`, `.service`, `.example`, `.env` and `.toml` were
  outside it, which is where the three remaining personal identifiers had
  collected — an absolute home path in the shipped face-worker unit, a LAN
  address in the worker's help text, and the author's email in a curl example. A
  scan that skips the files most likely to quote a real host is not a scan.

## 5. Smart search: the worker's model was wrong (fixed in the worker; a deployment rebuild may still be owed)

The 30,233 vectors Stainich had stored were not in CLIP space, and they are gone:
on 2026-12-11 the real ones were imported from the old Immich database with
`stainich import-ml` and the smart-search index was rebuilt over them, so ranking
now comes from CLIP. `docs/ml-parity.md` has the measurement (0.9990 against
Immich's vector, -0.0100 against ours) and the importer's contract.

**What was still wrong, and is now fixed in the worker.** Every *new* embedding is
written by `workers/clip/worker.py`, whose default ONNX export used to be
`Xenova/clip-vit-base-patch32` **quantised** — not the `ViT-B-32__openai` model
Immich runs, so uploads and the queued `clip` jobs were getting vectors in the
wrong space.

`workers/clip/worker.py` now defaults to Immich's own export
(`immich-app/ViT-B-32__openai`) for **both** towers: the text tower's `int32`
token ids are read off the model instead of assuming `int64`, the image path
resizes `INTER_CUBIC` and centre-crops exactly as `visual/preprocess_cfg.json`
declares, and the staged files carry the model key in their names
(`vit-b-32-openai-*`) so a `--model-dir` left over from the Xenova export is never
silently reused. The worker also honours any dtype the loaded graph declares, so
pointing a flag at the `fp16/` variant still works.

**What an existing deployment still has to do.** Vectors and query embeddings
written before this are in the old space, and no code change can tell them apart
from good ones, so rebuild once:

```sql
DELETE FROM clip_text_embeddings;   -- cached query vectors from the wrong encoder
```

then re-run `stainich clip-index` over the library (or re-queue the `clip` jobs)
so stored image vectors come from the same checkpoint. The importer path
(`stainich import-ml`, `docs/ml-parity.md`) stays the reference for what a correct
vector scores: 0.9990 against Immich's stored vector, where the quantised Xenova
encoder scored -0.0100.

The rest of the item, for the record: prove any replacement the same way — post
one photo to Immich's ML container and to the worker and compare the two vectors;
anything under 0.99 is a different space again.

## 6. Smart search: the bucket index needs replacing (decision pending)

Measured 2026-12-12, on a copy of the live index: an eight-probe query reads
1.9-19.9 MB of 512-byte quantised vectors and returns 5.0 of the 10 exact
neighbours; sixty-four probes reads 57-76 MB and returns 7.6. The live host
moves 1-5 MB/s for that access pattern under load, so a 2 s p95 allows about
2-5 MB per query. Recall 8/10 and a 2 s p95 are therefore not reachable by
tuning this structure, and the misses are the query's best matches, not
near-ties. A 64-byte scan signature was measured as a cheaper layout and
returned 0-1 of 10, so compact codes are not the answer either.

**Decided and shipped: the resident matrix.** Smart search now keeps the whole
int8 library in the service (107.5 MB, one allocation, loaded on the first
search) and scores all of it per query, ordering the shortlist by exact cosine.
Measured live: 49/50 exact neighbours (9.8 of 10) at 0.89-1.24 s per warm query,
181-253 MB current and 324.7 MB peak of a 402.7 MB cap, with a 360 MB guardrail
that drops the matrix and falls back to the bucket index (5.2 of 10) if the cap
gets close. The graph index remains in the tree and off; the copy of this
decision and its numbers are in `docs/ml-parity.md`.

**Resolved: the cold start.** The first smart search after a restart used to
take 255 s, because the load read 121 MB of `clip_index` at 1-5 MB/s and
saturated the disk (more than one in flight made every query slow, not just the
loader). The matrix is now the mapped file `clip-matrix-<owner>.bin` beside the
database, so the load is a single sequential map of page cache — measured ~1 ms
on a warm file, and no rebuild of the matrix at all — and the file is dropped
whenever `clip_index_state.built_at` moves. An owner that searched before the
first index existed is enabled again by the rebuild instead of staying off for
the life of the process. The layout, the lifecycle and the numbers are in
[`performance-and-security-audit.md`](performance-and-security-audit.md).

**Open: the worker's model** still writes new uploads into the wrong CLIP space
(§5); the resident matrix fixes ranking, not what arrives after it.
