# Format and extension parity with Immich

What Immich accepts and produces, what Stainich does today, and where the gaps
are. Status measured against Immich's published list
(`docs.immich.app/features/supported-formats` plus
`server/src/utils/mime-types.ts`) and against this tree on 2026-12-11.

Three different questions are easy to confuse, so they are separated here:

1. **Advertised** — what `/api/server/media-types` tells the app it accepts.
2. **Stored** — the upload is accepted and the row exists.
3. **Thumbnailed** — a picture can be rendered for it.

Stainich stores more than it can render. That is the whole gap.

## Images

| Format | Extensions | Immich | Advertised | Thumbnails | Note |
| --- | --- | :---: | :---: | :---: | --- |
| JPEG | `.jpg` `.jpeg` `.jfif` `.jpe` | yes | yes | **yes** | `image/jpeg` |
| PNG | `.png` | yes | yes | **yes** | `image/png` |
| GIF | `.gif` | yes | yes | **yes** (first frame) | `image/gif` |
| WEBP | `.webp` | yes | yes | **yes** | `x/image/webp` |
| BMP | `.bmp` | yes | yes | **yes** | `x/image/bmp` |
| TIFF | `.tif` `.tiff` | yes | yes | **yes** | `x/image/tiff` |
| MPO | `.mpo` | yes | no | probably | JPEG container: `image/jpeg` likely reads picture 1. Untested. |
| HEIC | `.heic` | yes | yes | **no** | no decoder; thumbnail request answers 500 |
| HEIF | `.heif` | yes | yes | **no** | same as HEIC |
| AVIF | `.avif` | yes | yes | **no** | no decoder |
| JPEG XL | `.jxl` | yes | yes | **no** | no decoder |
| SVG | `.svg` | yes | yes | **no** | needs a rasteriser |
| DNG / RAW | `.dng` `.cr2` `.cr3` `.nef` `.arw` `.rw2` `.orf` `.raf` `.pef` `.srw` | yes | yes | **yes** (embedded JPEG) | sensor data still needs libraw-class decoding; the camera's own preview is extracted and rendered, see [RAW previews and motion photos](#raw-previews-and-motion-photos) |
| RW2 | `.rw2` | yes | yes | **yes** (embedded JPEG) | Panasonic raw; `JpgFromRaw` (0x002E) |
| JPEG 2000 | `.jp2` | yes | no | **no** | no decoder |
| PSD | `.psd` | yes | no | **no** | needs a PSD reader |

## Videos

Thumbnails come from one keyframe, decoded in-tree
(`internal/vthumb`, build tag `vthumb`). Containers are read by
`gen2brain/demux`, which ships **mp4, mkv, avi, flv, ivf** readers; the codec
decoder is **H.264 only**. The display matrix in `tkhd` is read for ISO base
media (mp4, mov, m4v, 3gp) and a clean 0/90/180/270 quarter turn is applied to
the decoded frame; a tilted, scaled or mirrored matrix is treated as 0°, and
Matroska and FLV rotations are not read at all.

| Format | Extensions | Immich | Advertised | Thumbnails | Note |
| --- | --- | :---: | :---: | :---: | --- |
| MP4 | `.mp4` | yes | yes | **H.264 only** | container read; HEVC refused by codec guard |
| QuickTime | `.mov` | yes | yes | **H.264 only** | same ISO-BMFF path |
| M4V | `.m4v` | yes | yes | **H.264 only** | same family |
| 3GPP | `.3gp` `.3gpp` | yes | yes | **H.264 only** | same family |
| Matroska | `.mkv` | yes | yes | **H.264 only** | second container reader, already wired |
| WEBM | `.webm` | yes | yes | **no** | VP8/VP9 codec, no decoder (MKV reader could carry it) |
| AVI | `.avi` | yes | yes | **no** | AVI reader exists; codec is usually DivX/Xvid/MJPEG — no decoder |
| FLV | `.flv` | yes | yes | **H.264 only** | FLV reader wired; other codecs refused by the guard |
| MP2T | `.mts` `.m2ts` `.m2t` `.ts` | yes | no | **no** | no MPEG-TS reader at all |
| MPEG-1/2 | `.mpg` `.mpeg` `.mpe` | yes | yes | **no** | no MPEG-2 decoder |
| WMV | `.wmv` | yes | yes | **no** | no VC-1 decoder |
| OGG | `.ogv` | no | yes | **no** | we advertise something Immich does not list |
| MXF | `.mxf` | yes | no | **no** | broadcast container |
| INSTA360 | `.insv` | yes | no | **no** | dual-fisheye container |

## Behaviour that is not about a codec

| Area | Immich | Stainich |
| --- | --- | --- |
| Transcoding / HLS | H.264/VP9 renditions, adaptive playback | none, by decision; originals served as stored |
| Video thumbnails | ffmpeg, every supported container | one H.264 keyframe, mp4/mkv/flv only |
| Motion photos (Live Photos) | split into still + video, `livePhotoVideoId` set | not split; the pair is imported as two assets. The pure-Go detector and MP4 slicer are in tree but not wired, see below |
| XMP sidecars | read and written | `.xmp` read on upload; written back on edit, deleted with the asset, behind `sidecar_write_back` (off) |
| HEIC in a browser | converted to JPEG on the fly | original served as-is; browsers cannot render it |
| Undecodable image | thumbnail failure shown per asset | thumbnail request answers 500, no placeholder |
| Video rotation | honoured from the display matrix | honoured from `tkhd` for mp4/mov/m4v/3gp, quarter turns only |
| Video duration | ffprobe | parsed from `mvhd` (pure Go), already correct |

## What this library actually holds (2026-12-11)

Images: 183,269 jpeg, 14,301 png, 299 gif, 191 webp, 30 svg, 19 bmp, 7 avif,
45 octet-stream. **Zero HEIC/HEIF, zero DNG/RAW, zero JXL, zero JP2, zero PSD.**
The only affected images are 7 AVIF and 30 SVG.

Videos, 23,133 total: 22,906 mp4, 60 mkv, 51 mts, 41 avi, 39 webm, 17 3gp,
8 m4v, 6 mpg, 2 mov.

Codec sampling (2026-12-11, seven MP4/MOV and five MKV files pulled from the
library): every WhatsApp and Google-Takeout MP4 was **H.264**, while 2 of 6
camera MP4s and 3 of 5 MKVs were **HEVC**. That sample was drawn from the
camera files, so it says what camera footage is made of, not what the library
is made of; the census below measures the library. HEVC is real here — the
service has refused HEVC-family codecs for 14 distinct assets in one day — but it is
0.82% of the videos, not a third.

### HEVC census (2026-12-11)

The backlog needed the share, not the decoder. Every original is served from a
signed WebDAV URL that honours `Range`, so an asset can be typed without being
fetched: 16 KB of file head, a walk of the top-level box headers to find
`moov`, then at most 1 MiB of `moov` scanned for the `hvc1`/`hev1`/`avc1`
sample entry. No file was downloaded whole; the largest touched was 4.5 GB and
cost 16 KB of ranges. Non-ISO containers (mkv, avi, mts) were typed by scanning
64 KB of head for their codec strings instead.

The population is every live video row (`deleted_at` null), sampled in strata
because size is what separates the two populations: small files are shared and
exported, large ones are camera originals. Each stratum is systematic after
ordering by `size_bytes`.

| Stratum | Population | Sample | HEVC | Share |
| --- | ---: | ---: | ---: | ---: |
| under 100 KB | 1,595 | 20 | 0 | 0% |
| 100 KB – 4 MB | 13,567 | 20 (and 60 in a separate pass) | 0 | 0% |
| 4 – 10 MB | 3,933 | 40 | 0 | 0% |
| 10 – 100 MB | 3,714 | 40 | 1 | 2.5% |
| over 100 MB | 324 | 20 | 6 | 30% |
| **whole library** | **23,134** | **140** | **7** | **0.82%** |

| What | Number |
| --- | --- |
| HEVC assets, weighted estimate | 190 of 23,134 (0.82%) |
| Cluster bootstrap over the strata | 90% interval 0.28 – 1.62% |
| H.264 assets, weighted estimate | 22,706 (98.15%) |
| Bytes fetched for the whole census | 11,325,764 (10.8 MiB), zero full downloads |
| Wall clock, 200 assets including URL signing | 121 s |
| Unclassified | 6 of 140: 3 avi, 2 mts, 1 tiny broken mp4 |

The instrument was checked against the files the service had already refused:
all 7 refused `hvc1` mp4s whose original still resolved came back `hvc1`, so the 0% rows
are the sniffer looking and finding `avc1`, not the sniffer failing. The six
unclassified files are AVI, MPEG-TS and one 3 KB mp4 with a corrupt box size;
their head scan found no `HEVC`/`H265` string, and counting all six as HEVC
anyway would move the estimate to 2.25%, which is the pessimistic bound and not
the measurement.

The shape is the finding. HEVC is not spread through the library, it is
concentrated in the tail: none in the sample under 10 MB, 2.5% of 10–100 MB, 30%
of the 324 files over 100 MB. Those rows are samples, not totals, and one
counterexample is already known — `2fa2848f-3aca-42eb-9aab-d64c3a7d72bf` is a
5.9 MB `hvc1` original the service refused — so read the 0% as "rare below
10 MB", not as zero. A decoder would therefore be reached almost only by the
files that are expensive to read — a 300 MB HEVC original is exactly the case
where a thumbnail must not cost a wide read — and the 22,915 mp4s that make up
the bulk of the library are H.264 and already render.

## What closing each gap would take

Ordered by files affected in this library, cheapest first.

1. **HEVC video thumbnails** — measured 2026-12-11 and **not taken**: HEVC is
   0.82% of the library (190 of 23,134, 90% interval 0.28-1.62%), so the census
   gate is what settled this bullet, not a decode. The shape is what makes it a
   no rather than a close call — HEVC is rare below 10 MB and most of it sits in
   the 324 files over 100 MB, which is where a keyframe decode costs the widest
   read. `gen2brain/h265` through the low-level single-picture decoder
   remains the only acceptable path if the tail ever grows: the buffered reader
   measured 106-149 MB peak against 12 MB for one IDR, which is why the stub in
   `internal/vthumb` refuses `hvc1`/`hev1` up front and costs only the sample
   entry. Revisit when the share moves: an iPhone uploading HEVC by default
   would put camera originals in the 10-100 MB stratum, and that is the number
   to check, not this one.
2. **XMP sidecars** — done 2026-12-11, no codec work and no new dependency.
   `POST /api/assets` reads the `sidecarData` part through
   `media.ParseSidecarXMP` (`encoding/xml`, stdlib) and puts `dc:description`,
   `xmp:Rating` and `exif:GPSLatitude`/`GPSLongitude` on the asset's exif row,
   the sidecar winning over the embedded values for the fields it carries.
   `features.sidecar` is now true, which is what makes the app send the part at
   all. The packet is *not* copied into the library on upload: nothing reads one
   back yet, so a copy would be one extra WebDAV object per upload for no
   reader. The other direction landed the same day behind an off-by-default
   flag: `media.EncodeSidecarXMP` writes the same fields to
   `<original path>.xmp` when an edit changes them, and the purge path deletes
   that packet. Numbers below.
3. **FLV wiring** — done 2026-12-11, no new dependency: the demuxer already
   read it, the guard now accepts AVC, and `.flv` is classified as video so the
   thumbnail path reaches it. Numbers below. A handful of files.
4. **Video rotation** — done 2026-12-11, no new dependency: the `tkhd` matrix is
   parsed off the existing `ReaderAt` and a clean quarter turn is applied to the
   one decoded keyframe, so a landscape-coded portrait video is no longer shown
   sideways. Zero files in this library need it today; numbers below.
5. **WEBM/VP8-VP9** — needs a VP8/VP9 decoder; the Matroska reader already
   handles the container.
6. **HEIC/HEIF, AVIF, JPEG XL, JPEG 2000, SVG stills** — one decoder each. Zero
   files today; matters the day an iPhone uploads HEIC.
7. **MTS/MPEG-TS** — a new container reader plus H.264-only decode; 51 files.
8. **RAW/DNG/RW2 previews** — done 2026-12-13, no new dependency: the camera's
   own embedded JPEG is extracted from the container and rendered, so a RAW
   gets a real tile without a libraw-class decode. Sensor data is still
   undecoded by design. Numbers below.
9. **PSD, AVI, MPEG-2, WMV, MXF** — cgo libraw, or decoders that do not exist in
   usable pure-Go form. Out of scope for a `CGO_ENABLED=0` binary.

Explicitly not planned: transcoding/HLS and browser-side HEIC conversion. The
first is the reason ffmpeg would otherwise be needed, and it was declined on
purpose. Motion photos are the other thing ffmpeg is usually brought in for, and
they are now served without it — the appended MP4 is a byte range of the
original, see below.

## XMP import numbers (2026-12-11)

Measured on the same tree, `CGO_ENABLED=0 -tags vthumb`, deployed to the
2-core host.

| What | Number |
| --- | --- |
| Binary, before / after | 14,217,400 / 14,225,592 bytes (+8,192) |
| New dependencies | none: `encoding/xml` from the stdlib |
| Parse, 620-byte darktable packet | 20 µs/op, 4.7 KB/op |
| Parse, 64 KiB packet | 2.2 ms/op, 524 KB/op |
| Parse, 1 MiB (the cap) | 32 ms/op, 8.2 MB/op |
| Requests added per upload | none: no WebDAV read or write |

The cap is what keeps that last row bounded: the part is read with
`io.LimitReader` at 1 MiB + 1 byte, and a larger packet is logged and dropped
rather than buffered. That drop is deliberate and does not fail the upload — a
broken caption must not make the phone retry a photo forever — so the failure
mode is "photo stored, caption lost" instead of "photo never backs up".

Live on the real library: a 408-byte JPEG uploaded with a 620-byte packet came
back `201` with `description: "Parity run 2026-12-11"`, `rating: 4`,
`latitude: 48.858333`, `longitude: 2.35`; the same JPEG without a packet came
back with all four null; a 1,100,036-byte packet came back `201` with all four
null and one log line (`sidecarData is 1048577 bytes, over the 1048576 byte
limit, ignored`). All sample assets were force-deleted afterwards.

Upload latency is unchanged in any way this diff can cause, and is dominated by
the WebDAV host: six 0.5 KB uploads measured 3.8-47 s end to end, in pairs of
with/without a sidecar of 47.1/44.1 s, 32.9/11.2 s and 5.3/3.8 s. The spread is
the DAV PUT, not the parse.

Service after deploy, settled 45 s after the restart:
`MemoryCurrent=274,087,936`, `MemoryPeak=297,881,600`,
`MemoryMax=402,653,184`; the same unit before the change read 289,202,176 /
337,616,896 / 402,653,184. The peak is unchanged within the noise of the OCR
and smart-search queues, so nothing here moves the cgroup headroom.

## XMP write-back numbers (2026-12-11)

Measured on the same tree, `CGO_ENABLED=0 -tags vthumb`, deployed to the
2-core host. The switch is `sidecar_write_back` and it ships off.

| What | Number |
| --- | --- |
| Binary, before / after | 14,270,648 / 14,278,840 bytes (+8,192) |
| New dependencies | none: `encoding/xml` was already linked for the import half |
| Packet, caption + rating + GPS | 638 bytes |
| Encode that packet | 1.85 µs/op, 1,190 B/op, 4 allocs/op |
| Encode and parse it back | 11.6 µs/op, 5,864 B/op, 110 allocs/op |
| Requests per changed edit | one `PUT` to `<original path>.xmp`, no `stat`, no `MKCOL` |
| Requests per permanent delete | one `DELETE` of the same derived path, `404` is success |
| Requests with the flag off | none, and no extra row read |

`PUT` is idempotent, which is what removes the `stat` from the design: the packet
goes to the derived path whether or not one is already there. One request per
changed edit, one per permanent delete, no queue, no goroutine, no read-back and
no sweep — the purge deletes the packet in the same loop that deletes the
original, so nothing can outlive its asset. The write runs under a 3 s timeout,
because the edit is already stored by then: a failed or timed-out `PUT` is
logged and the client still gets its `200`. `DeleteFile` already treats `404` and
`410` as success, so the missing-packet case is not even logged.

The `PUT` is the only request. `PutStream` creates parent collections first,
which costs a `MKCOL` per path segment — six requests for a library path, on a
write whose directory is the original's and therefore already exists — so the
packet goes through `PutStreamExisting`, the same write without the collection
walk. `TestEditWritesPacketInOneRequest` counts every request the mock storage
host served and asks for exactly one; against `PutStream` it reports the six
(`MKCOL` x5 plus the `PUT`), so the guard is not cosmetic. `EncodeSidecarXMP` writes a minimal
packet — the packet pseudo-instruction, `x:xmpmeta`, one `rdf:Description` with
`xmp:Rating` and the two `exif:GPS*` attributes, and the caption inside
`dc:description/rdf:Alt` — so it is 638 bytes with something in every field, and
its output parses back through `ParseSidecarXMP` unchanged, `&`, `<`, quotes and
non-ASCII included. A caption long enough to push the packet past the 1 MiB cap
is dropped and the packet rebuilt with the rating and location, because a packet
the parser refuses is worse than one without a caption.

Scope, stated plainly: the hook sits on `w5ApplyAssetUpdate`, which is the only
writer of description, rating and GPS in this server, and on `w5HardDelete`,
which is the force-delete and empty-trash path. Deleting *just the file* of a
trashed asset keeps the row and therefore keeps the packet. External assets and
read-only libraries are skipped, and so is an upload: the import half's contract
that an upload writes no `.xmp` still holds.

Live on the real library, flag off (the shipped state): an 850-byte JPEG went up
(the client saw `HTTP 000` on a 120 s timeout while the storage `PUT` had in fact
landed, and the retry answered `200 duplicate`), a description, rating and GPS
edit answered `200` with `description: "Write-back probe 2026-12-11"`,
`rating: 3`, `latitude: 48.858333`, `longitude: 2.35`, and a `PROPFIND` on
`.../xmpwb-probe.jpg.xmp` answered `404` while the original answered `207`. No
`sidecar` line appeared in the journal, which is what "no request" looks like.
A no-change edit answered `200` in 16.2 s and a rating-only edit in 16.3 s —
this host's own handler cost, which the flag-off path cannot touch, since it
adds one boolean test and no query — and the description edit that reindexes FTS
took 28.0 s. The probe was force-deleted afterwards: `204` in 7.7 s, the asset
then `404`, and both the original and the derived path `404` on the storage host.

Service after deploy, settled 45 s after the restart:
`MemoryCurrent=207,032,320`, `MemoryPeak=299,200,512`,
`MemoryMax=402,653,184`; the same unit before the change read 212,987,904 /
337,354,752 / 402,653,184. The post-restart peak reset is why the peak is lower
rather than higher, and 20 minutes later the same unit read 259,174,400 current
against the untouched 299,200,512 peak, which is the OCR and smart-search
queues filling their own cache, not the edit path.

## FLV numbers (2026-12-11)

Measured on the same tree, `CGO_ENABLED=0 -tags vthumb`, deployed to the
2-core host.

| What | Number |
| --- | --- |
| Binary, before / after | 14,225,592 / 14,266,552 bytes (+40,960) |
| New dependencies | none: the `flv` reader was already in the pinned `gen2brain/demux` module, previously unlinked |
| Decode, 4,824-byte 64x48 H.264 FLV | 205 µs/op, 179 KB/op, 168 allocs/op |
| Thumbnail request, first / cached | 251 ms / 94 ms (1,659-byte 64x48 JPEG) |
| Upload / force delete | 38.8 s / 17.8 s (WebDAV dominated) |

The guard runs before any sample is read: a FLV whose legacy codec is not 7
(AVC) or whose Enhanced RTMP fourcc is not `avc1` is refused, so an HEVC FLV
still costs only its tag index. `.flv` now classifies as `VIDEO` /
`video/x-flv` on upload and that MIME is admitted to the thumbnail path;
without both edits the decoder would never be reached.

Live on the real library: the demuxer's 4,824-byte `h264_aac.flv` fixture came
back `201`, its first thumbnail was `200 image/jpeg` 64x48 in 251 ms, the
second was 94 ms from cache, and the asset was force-deleted afterwards
(`404`). The log line was `thumbnail: decoded a video frame for
1521e31c-... (read 4824 bytes of 4824)`.

Service after deploy, settled: `MemoryCurrent=194,076,672`,
`MemoryPeak=288,899,072`, `MemoryMax=402,653,184`; the unit before the change
read 181,157,888 / 337,604,608 / 402,653,184. The post-restart peak reset is
why the peak is lower rather than higher; the +40 KB of text is the FLV reader
and does not move the cgroup headroom.

## Video rotation numbers (2026-12-11)

Measured on the same tree, `CGO_ENABLED=0 -tags vthumb`, deployed to the
2-core host.

| What | Number |
| --- | --- |
| Binary, before / after | 14,266,552 / 14,270,648 bytes (+4,096) |
| New dependencies | none: nine big-endian int32 read off the existing `ReaderAt` |
| Decode, 5,216-byte 64x48 H.264 mp4, 0° matrix | 55.3 µs/op, 98,757 B/op, 89 allocs/op |
| Decode, same file with a 90° matrix | 67.9 µs/op, 111,070 B/op, 91 allocs/op |
| Quarter turn on a real 1080p keyframe | one extra RGBA buffer, 8,294,400 bytes, one pass |
| Thumbnail request, rotated fixture | 685 ms cold, 84-109 ms cached (642-byte 48x64 JPEG) |
| Upload | 93.4 s (WebDAV dominated) |

The 4 KB is the matrix reader: the boxes of the movie box are walked a header
at a time and the first 96 bytes of one track header are read, so no media data
is touched and nothing is buffered beyond that. Those reads land inside blocks
the sample index has already fetched, so the ranged WebDAV reader issues no
extra request: two live mp4s thumbnailed after the deploy logged `read 1048576
bytes of 1106214` and `read 1041511 bytes of 1041511`, one 1 MiB block each.
That block size later dropped to 256 KiB (commit `e207376`), so the same read is
issued as four blocks and one video stays at 2 MiB resident instead of 8 MiB;
the trade is recorded in
[`performance-and-security-audit.md`](performance-and-security-audit.md).
The matrix maps the coded frame onto the display — `x' = a*x + c*y`,
`y' = b*x + d*y` — so only `matrix[0]`, `[1]`, `[3]` and `[4]` are consulted,
and only the four exact quarter turns (16.16 fixed point, ±65536) are applied.
Anything tilted, scaled or mirrored is shown as coded rather than guessed at.

The cost of a turn is one RGBA buffer of the coded frame and one pass over it.
For 1080p video that is the 8.3 MB row above, transient and freed with the
picture; for the 64x48 fixture it is the 12,288-byte difference between the two
decode rows. A 0° file — every sampled file in this library — allocates
nothing extra and runs the pass zero times, which is why the decision to leave
`internal/vthumb`'s single-keyframe path untouched matters: the buffered reader
it replaces measured 106-149 MB peak, and rotation does not change that
reasoning.

Live on the real library, against a real 0° asset (`198f0c29-7c61-4a11-9406-22ae9dd73153`,
a WhatsApp mp4 whose `tkhd` matrix was read as `[1, 0, 0; 0, 1, 0]` before the
deploy): `200 image/jpeg`, 5,275 bytes in 105 ms before and 5,275 bytes in
82-372 ms after, byte-identical to the pre-deploy body — the sample the library
actually holds renders exactly as it did. The slow end of that range is the
first request after each of the two restarts, not a decode.

The rotation path was proven live with a synthesised 5,216-byte 64x48 mp4
carrying a 90° matrix (asset `14ae691d-5e86-4cfe-9a1a-7a9065723f65`, left by the
run rather than deleted): upload `201`, log line `thumbnail: decoded a video
frame for 14ae691d-… (read 5216 bytes of 5216)`, thumbnail `200 image/jpeg`
642 bytes at **48x64**, the coded dimensions swapped, dark top row (56) and
light bottom row (205) — the coded left half became the top, so the frame was
turned clockwise. The same fixture is the repository test: it is built in Go
from I_PCM macroblocks, because no H.264 sample belongs in the tree.

Service after deploy, settled 45 s after the restart:
`MemoryCurrent=192,843,776`, `MemoryPeak=192,843,776`,
`MemoryMax=402,653,184`; the unit before the change read 171,048,960 /
337,227,776 / 402,653,184. The measurement was taken before any rotated frame
had been decoded — the fixture above was thumbnailed two minutes later — so no
part of it can be this change's extra buffer, and the peak is the post-restart
reset the FLV measurement already saw. 4 KB of matrix parsing does not move the
cgroup headroom.

## RAW previews and motion photos

Two readers landed in `internal/media` without touching `go.mod`:

| Reader | Entry points | What it reads |
| --- | --- | --- |
| RAW embedded-JPEG preview and metadata | `ExtractRAWPreview`, `ExtractMeta`, `IsRAWExtension`, `ThumbCache.GenerateFromReaderAt` | `.dng` `.cr2` `.cr3` `.nef` `.arw` `.rw2` `.orf` `.raf` `.pef` `.srw`: TIFF IFD0/IFD1/SubIFD walks with `JPEGInterchangeFormat`, single-strip JPEG `Compression` 6/7 and Panasonic `JpgFromRaw` (0x002E); Fujifilm RAF's header fields at 0x54/0x58; Canon CR3's `moov` -> `uuid` -> `PRVW`/`THMB`/`CMT1` |
| Motion photo detector and slicer | `DetectMotionPhoto`, `OpenMotionPhotoVideo` | Google Camera v1 `GCamera:MicroVideoOffset`, Pixel and Ultra HDR `Container:Directory` with `Item:Semantic="MotionPhoto"`, Samsung's `MotionPhoto_Data` marker |

Both read attacker-supplied offsets, so every read is bounded:

| Bound | Value |
| --- | --- |
| Preview blob | 20 MiB; anything larger is refused before a read |
| TIFF header window | 1 MiB; an IFD or value outside it is skipped, not followed |
| IFD walk | 32 directories, 256 entries each, visited-offset map against cycles |
| ISO-BMFF walk (CR3) | 256 boxes, `mdat` skipped by its size field, never read |
| Motion-photo head / tail | 128 KiB JPEG head, 256 KiB Samsung tail search |
| Video candidate | `0 < offset < fileSize`, length >= 24, `ftyp` at the offset with box size 16..4096 |

The preview chooser is what makes the two call sites cheap: it probes each
candidate's SOF with a 128 KiB read and picks the smallest JPEG that covers the
requested bound (250px for `thumbnail`, 1440px for `preview`), falling back to
the largest valid one. A grid tile therefore renders from the camera's ~30 KB
preview, and the full decode budget check still applies to the chosen preview
before any pixel memory is allocated.

They are reachable end to end since 2026-12-13:

| Where | What it does |
| --- | --- |
| `media.ClassifyExt` / `media.ProbeHeader` | the ten RAW extensions classify as `IMAGE` with their own MIME type, and the header probe reads the camera fields through `ExtractMeta` |
| `GET /api/server/media-types` | advertises all ten `image/x-*` RAW types, so the app knows the server accepts them |
| `POST /api/assets` | a RAW is stored as an `IMAGE` and its tile hash and dimensions come from the embedded preview through `GenerateFromReader` |
| `GET /api/assets/{id}/thumbnail?size=thumbnail\|preview` | opens a range reader on the original and renders `GenerateFromReaderAt` inside the decode slot |
| `GET /api/assets/{id}/video/playback` | answers a motion photo's still with the appended MP4 as a `video/mp4` range of the original |

The measured cost is the reason the range reader is there rather than a plain
download. A synthetic 16 MiB DNG carrying a 1600x1200 embedded preview, served
by a byte-range WebDAV host, was rendered at both sizes for:

| Request | Bytes read from storage | Of the file |
| --- | --- | --- |
| `?size=thumbnail` | 1,310,720 | 7.8% |
| `?size=preview` | 1,310,720 | 7.8% |

Five 256 KiB blocks: the 1 MiB header window the IFD walk reads, plus the block
the preview itself sits in — the preview was placed 2 MiB into the file to prove
the reader seeks. The padding after it never crosses the wire, which is the whole
point: the same preview costs the same five blocks whatever the sensor size. A
host that answers no byte ranges refuses the tile as unavailable instead of
falling back to decoding the container as an image.

Neither reader decodes anything the tree could not already decode: the RAW path
extracts a JPEG the camera wrote, and the motion-photo path reads an XMP length
and validates the box at the computed offset. Both are `CGO_ENABLED=0` and add
no dependency. A motion photo stays one asset with `type = "IMAGE"`, so the
timeline still shows the still, and the video is never duplicated or re-encoded.

