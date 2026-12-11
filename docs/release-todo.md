# Release TODO

Deferred work that must be settled before PicLite is published. Nothing here
blocks development; each item is a decision already made, with the mechanical
steps left to run.

## 1. Module path: keep `chaonius/piclite` for now

The rename to `github.com/andreisugu/piclite` is postponed. Until it happens,
the module path stays `chaonius/piclite` and `README.md` deliberately does not
name it, so the README does not need editing when the rename lands.

Run the rename as its own commit, with no behaviour changes mixed in:

1. Change the module directive:

   ```sh
   go mod edit -module github.com/andreisugu/piclite
   ```

2. Rewrite the imports in every Go file:

   ```sh
   grep -rl 'chaonius/piclite' --include='*.go' . \
     | xargs sed -i 's|chaonius/piclite|github.com/andreisugu/piclite|g'
   ```

   Only Go files and `go.mod` carry the path today; this note mentions it too
   and will keep doing so. After the rewrite,
   `grep -rn 'chaonius/piclite' --include='*.go' .` must print nothing, and the
   module line in `go.mod` must be the new path.

3. Re-run the gate on the renamed tree:

   ```sh
   go mod tidy
   gofmt -s -l cmd internal
   CGO_ENABLED=0 go vet ./...
   CGO_ENABLED=0 go test ./...
   CGO_ENABLED=0 go build -trimpath ./cmd/piclite
   ```

4. Confirm the release guard still passes. It scans file contents, not import
   paths, so a clean rename changes nothing:

   ```sh
   go test ./internal/releasecheck -run TestNoDeploymentIdentifiers -v
   ```

5. CI needs no edit: every workflow path is relative (`./cmd/piclite`, `./...`).

6. Commit as `refactor: move module path to github.com/andreisugu/piclite` and
   mention in the body that no import behaviour changed.

Do not rename on a branch that also carries features or fixes; the diff is
mechanical and should read that way.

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
  before this, so a description edited in PicLite never reached a `.xmp` and no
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
  PicLite itself.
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

- Pick the hosting location and add the remote, then push `main`.
- Tag the release and state the supported Immich app version in the notes. The
  API target is 3.4.2; the conformance test is the evidence.
- Build and publish `linux/amd64` and `linux/arm64` binaries with checksums, or
  say explicitly that only source is published.
- Re-read `README.md` for claims that have aged: sizes, the pre-release banner,
  the supported app version.
- Enable private vulnerability reporting on the repository, as `SECURITY.md`
  assumes it.
- Publish only after `go test ./internal/releasecheck` is green on the exact
  tree being pushed. It now walks 187 product files instead of 181: `.py`,
  `.service`, `.example`, `.env` and `.toml` were outside the scan, which is
  where the three remaining personal identifiers had collected — an absolute
  home path in the shipped face-worker unit, a LAN address in the worker's help
  text, and the author's email in a curl example. A scan that skips the files
  most likely to quote a real host is not a scan.
