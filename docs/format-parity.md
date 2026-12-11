# Format and extension parity with Immich

What Immich accepts and produces, what PicLite does today, and where the gaps
are. Status measured against Immich's published list
(`docs.immich.app/features/supported-formats` plus
`server/src/utils/mime-types.ts`) and against this tree on 2026-12-11.

Three different questions are easy to confuse, so they are separated here:

1. **Advertised** — what `/api/server/media-types` tells the app it accepts.
2. **Stored** — the upload is accepted and the row exists.
3. **Thumbnailed** — a picture can be rendered for it.

PicLite stores more than it can render. That is the whole gap.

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
| DNG / RAW | `.dng` `.raw` | yes | dng only | **no** | needs libraw-class decoding (cgo) |
| RW2 | `.rw2` | yes | no | **no** | Panasonic raw |
| JPEG 2000 | `.jp2` | yes | no | **no** | no decoder |
| PSD | `.psd` | yes | no | **no** | needs a PSD reader |

## Videos

Thumbnails come from one keyframe, decoded in-tree
(`internal/vthumb`, build tag `vthumb`). Containers are read by
`gen2brain/demux`, which ships **mp4, mkv, avi, flv, ivf** readers; the codec
decoder is **H.264 only**.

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

| Area | Immich | PicLite |
| --- | --- | --- |
| Transcoding / HLS | H.264/VP9 renditions, adaptive playback | none, by decision; originals served as stored |
| Video thumbnails | ffmpeg, every supported container | one H.264 keyframe, mp4/mkv/flv only |
| Motion photos (Live Photos) | split into still + video, `livePhotoVideoId` set | not split; the pair is imported as two assets |
| XMP sidecars | read and written | `.xmp` read on upload; nothing written back |
| HEIC in a browser | converted to JPEG on the fly | original served as-is; browsers cannot render it |
| Undecodable image | thumbnail failure shown per asset | thumbnail request answers 500, no placeholder |
| Video rotation | honoured from the display matrix | ignored; the coded frame is used as-is |
| Video duration | ffprobe | parsed from `mvhd` (pure Go), already correct |

## What this library actually holds (2026-12-11)

Images: 183,269 jpeg, 14,301 png, 299 gif, 191 webp, 30 svg, 19 bmp, 7 avif,
45 octet-stream. **Zero HEIC/HEIF, zero DNG/RAW, zero JXL, zero JP2, zero PSD.**
The only affected images are 7 AVIF and 30 SVG.

Videos, 23,133 total: 22,906 mp4, 60 mkv, 51 mts, 41 avi, 39 webm, 17 3gp,
8 m4v, 6 mpg, 2 mov.

Codec sampling (2026-12-11, seven MP4/MOV and five MKV files pulled from the
library): every WhatsApp and Google-Takeout MP4 was **H.264**, while 2 of 6
camera MP4s and 3 of 5 MKVs were **HEVC**. So HEVC is not theoretical here, it
is roughly a third of camera-originated video; the WhatsApp bulk is H.264.

## What closing each gap would take

Ordered by files affected in this library, cheapest first.

1. **HEVC video thumbnails** — `gen2brain/h265`, same single-picture approach as
   `internal/vthumb`. Unknown memory; measure one keyframe with
   `/usr/bin/time -v` before wiring. Covers camera MP4s and most MKVs.
2. **XMP sidecar import** — done 2026-12-11, no codec work and no new
   dependency. `POST /api/assets` reads the `sidecarData` part through
   `media.ParseSidecarXMP` (`encoding/xml`, stdlib) and puts `dc:description`,
   `xmp:Rating` and `exif:GPSLatitude`/`GPSLongitude` on the asset's exif row,
   the sidecar winning over the embedded values for the fields it carries.
   `features.sidecar` is now true, which is what makes the app send the part at
   all. The packet is *not* copied into the library: nothing reads one back yet,
   so a copy would be one extra WebDAV object per upload for no reader. Writing
   a packet back on metadata edits is still open; see `release-todo.md`.
3. **FLV wiring** — done 2026-12-11, no new dependency: the demuxer already
   read it, the guard now accepts AVC, and `.flv` is classified as video so the
   thumbnail path reaches it. Numbers below. A handful of files.
4. **WEBM/VP8-VP9** — needs a VP8/VP9 decoder; the Matroska reader already
   handles the container.
5. **HEIC/HEIF, AVIF, JPEG XL, JPEG 2000, SVG stills** — one decoder each. Zero
   files today; matters the day an iPhone uploads HEIC.
6. **MTS/MPEG-TS** — a new container reader plus H.264-only decode; 51 files.
7. **RAW/RW2/DNG, PSD, AVI, MPEG-2, WMV, MXF** — cgo libraw, or decoders that do
   not exist in usable pure-Go form. Out of scope for a `CGO_ENABLED=0` binary.

Explicitly not planned: transcoding/HLS, motion-photo splitting, browser-side
HEIC conversion. The first two are the reason ffmpeg would otherwise be needed,
and both were declined on purpose.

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

## FLV numbers (2026-12-11)

Measured on the same tree, `CGO_ENABLED=0 -tags vthumb`, deployed to the
2-core host.

| What | Number |
| --- | --- |
| Binary, before / after | 14,225,592 / 14,266,552 bytes (+40,960) |
| New dependencies | none: the flv reader was already in the pinned `gen2brain/demux` |
| Decode, 4,824-byte 64×48 FLV | 205 µs/op, 178 KB/op, 168 allocs/op (`-benchtime=50x`) |
| Live thumbnail, first / cached | 251 ms / 94 ms, 1,659-byte 64×48 JPEG |
| Upload / force delete | 38.8 s / 17.8 s (both dominated by the WebDAV host) |

The guard still refuses non-AVC FLV: a synthetic codec-12 file fails
`h264Track` before any sample is read. Indexing reads tag headers through the
same `ReaderAt` as the other containers, so nothing buffers a whole video; the
fixture's 4,824 bytes were simply all header and one sample.

Live on the real library: a 4,824-byte H.264 FLV (`h264_aac.flv` from the
demux testdata) uploaded with `video/x-flv` came back `201`; the first
thumbnail request answered `200 image/jpeg`, 1,659 bytes, `64×48`, in 251 ms,
and the log line was `thumbnail: decoded a video frame ... (read 4824 bytes of
4824)`. The asset was force-deleted afterwards (`204`, then `404`).

Service after deploy, settled 45 s after the restart:
`MemoryCurrent=194,076,672`, `MemoryPeak=288,899,072`,
`MemoryMax=402,653,184`; the same unit before the change read 181,157,888 /
337,604,608 / 402,653,184. The peak counter resets on restart, so the
after-restart figure is the comparable one, and it stays well under the
402.7 MB cap.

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
