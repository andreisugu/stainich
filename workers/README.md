# Stainich workers

Immich's ML service has three task groups — facial recognition, OCR and CLIP.
Stainich runs the same three as **offloaded workers**: the VM only stores a job
queue and applies results, while the inference runs on your PC, laptop or a
Colab GPU session. Nothing model-sized lands on the 1 vCPU / 128 MiB server.

The fourth worker is not ML at all: `thumb/` renders the thumbnails the server
cannot decode itself.

| Worker | Directory | Job types | Model (on the worker) | Result |
|---|---|---|---|---|
| Face detection | `face/` | `face` | YuNet ONNX, 228 KB | boxes + 5 landmarks → `asset_faces` |
| Face recognition | `face/` | `face-embed` | ArcFace `w600k_r50` (~166 MB) | 512-d embeddings → people clustering |
| OCR | `ocr/` | `ocr` | RapidOCR (ONNX, ~15 MB) | text → search index |
| CLIP | `clip/` | `clip`, `clip-text` | `ViT-B-32__openai` (visual + textual) | smart search |
| Media thumbnails | `thumb/` | `media-thumb` | none (ffmpeg, optional Pillow) | two JPEGs per asset |

## Queue contract

- `POST /api/jobs/claim` with a `worker.jobs` scoped API key and a lease; the
  worker gets `claimToken` + `leaseUntil`.
- `POST /api/jobs/{id}/result` / `.../fail` must echo `workerId` + `claimToken`.
- Heartbeat at a third of the lease keeps claims alive.
- **Claims expire and workers conform**: if a worker goes offline, another may
  claim the same job; the stale worker's result gets `409 claim_lost` and it
  discards its work. A retry from the current owner is idempotent (applied once).
- `GET /api/jobs/{id}` returns type/payload (clip-text carries its query),
  `GET /api/jobs/{id}/image?size=preview` serves the pixels,
  `GET /api/jobs/{id}/faces` serves detected faces for embedding.

The media-thumb worker speaks the same `/api/jobs/*` group as the ML workers. Only
the answer differs: two files instead of a row.

| Call | Purpose |
|---|---|
| `POST /api/jobs/claim` | claim `media-thumb` jobs (`limit: 1`) |
| `GET /api/assets/{assetId}/original` | the bytes, streamed to a temp file |
| `POST /api/jobs/{id}/thumbnail?size=thumbnail` or `size=preview`, plus `workerId` + `claimToken` | one raw JPEG each, written into the thumbnail cache |
| `POST /api/jobs/{id}/result` | `{"workerId", "claimToken", "result": {"sizes": [...]}}` |
| `POST /api/jobs/{id}/fail` | `{"workerId", "claimToken", "error": ...}` when nothing rendered |

The rendition route takes the JPEG as the request body, so the claim that owns the
job travels in the query string (`?workerId=&claimToken=`; `X-Worker-Id` and
`X-Claim-Token` do the same). A claim that was reclaimed answers `409 claim_lost`
and the upload is refused rather than overwriting the new owner's file.

**How jobs get queued.** Nothing asks for them by hand: the server queues one
`media-thumb` job per asset it cannot render itself — a video whose codec this
build has no decoder for (HEVC, VP9, AVI, MTS), a build compiled without the video
decoder at all, or a still in a format no registered decoder reads (HEIC, AVIF,
JXL). The queue keeps one row per (type, asset), so a grid that scrolls past the
same clip queues it once; once a rendition lands, the asset's remembered
permanent failure is dropped and the next request serves the real thumbnail.

### What `thumb/worker.py` does per job

1. Claims one `media-thumb` job and streams `GET /api/assets/{assetId}/original`
   into a temp file — never into RAM, and never past `--max-bytes`.
2. Picks the path from the payload (`{"type": "VIDEO"|"IMAGE", "originalFileName"}`),
   falling back to the extension when the server did not type the asset.
3. Renders two auto-oriented JPEGs at quality 82: `thumbnail` ≤ 250 px and
   `preview` ≤ 1440 px on the long edge, never upscaled.
   - Videos: one frame via `ffmpeg -frames:v 1 -vf scale=… -q:v 3`.
   - Stills: Pillow first (`pillow-heif` registers HEIC/AVIF when installed) and
     ffmpeg as the fallback for whatever Pillow cannot open.
4. Uploads each rendition, then marks the job complete with the sizes it managed;
   if nothing rendered it reports `/fail` with the decoder's message.
5. Deletes the whole spool directory in a `finally`, so a decode error, a lost
   claim or a Ctrl-C leaves nothing behind.

## Backfilling the existing library

Detection is queued automatically for new uploads; older assets are backfilled
in bounded batches by an admin:

```sh
curl -X POST http://<server>/api/jobs/backfill \
  -H "Authorization: Bearer <admin token>" -H 'Content-Type: application/json' \
  -d '{"type":"ocr","limit":500}'      # types: face, face-embed, ocr, clip
# -> {"queued":500,"remaining":192914}   (loop until remaining hits 0)
```

## Running each worker

```sh
# detection (bundled YuNet)
./face/setup.sh && .venv/bin/python face/worker.py --mode detect

# recognition (bring an ArcFace 512-d ONNX)
EMBED_MODEL=~/models/w600k_r50.onnx .venv/bin/python face/worker.py --mode embed

# OCR (Python 3.12 + rapidocr-onnxruntime)
uv venv --python 3.12 .venv && uv pip install --python .venv/bin/python rapidocr-onnxruntime
.venv/bin/python ocr/worker.py

# CLIP (on Colab the models are fetched automatically; locally point it at files)
.venv/bin/python clip/worker.py --model-dir /content/models   # downloads the Immich export
.venv/bin/python clip/worker.py --image-model ~/models/visual.onnx \
  --text-model ~/models/textual.onnx --vocab ~/models/vocab.json --merges ~/models/merges.txt

# media thumbnails (stdlib + ffmpeg; Pillow is optional but faster for stills)
python3 thumb/worker.py --ffmpeg /usr/bin/ffmpeg          # or a systemd timer with --once
```

Every worker takes `STAINICH_URL`, `STAINICH_KEY`/`STAINICH_KEY_FILE`, `--lease`
and `--once`; the ML workers add `--batch`/`--poll`, the thumb worker
`--poll-min`/`--poll-max`.

### Cost knobs (RSS, CPU and idle writes)

One connection per worker thread is kept alive for every API call instead of a
new TCP/TLS handshake per request, and a socket the other end dropped is
reconnected once and retried, so an idle keep-alive timeout is invisible.

| Knob | Worker | Default | Why |
|---|---|---|---|
| `--types` (`JOB_TYPES`) | clip | `clip,clip-text` | Fetches and loads only the half this worker serves; a text-only worker never holds the visual encoder (~half the RSS) and never downloads its 335 MiB |
| `--threads` (`ORT_THREADS`) | clip | `min(4, cpus)` | onnxruntime intra-op threads, with one inter-op thread: a batch of 2 must not claim every core |
| `--size` (`THUMB_SIZE`) | clip | `thumbnail` | CLIP resizes to 224×224 anyway; `thumbnail` is Stainich's EXIF-embedded preview (no full-res decode) |
| `--poll` / `--max-poll` | clip | `0.5 s` → `2 s` (`clip-text`), `10 s` (images only) | An idle claim is a SQLite write on the server; the poll backs off ×1.5 while empty and snaps back to `--poll` on the first claim |
| `--poll-min` / `--poll-max` | thumb | `1 s` → `15 s` | Same reasoning, with no deadline to serve: a thumb job may wait, so an idle worker costs 4 claims a minute instead of 60 |
| `--max-bytes` | thumb | 512 MiB | One original is spooled per job; the cap keeps a hostile or simply huge file from filling the disk |
| `--lease` | thumb | `600 s` | A 512 MiB download plus a video decode is minutes; the heartbeat renews at lease/3 (the server clamps to 900 s) |

The CLIP worker keeps a short 2 s ceiling whenever it answers `clip-text`, so a
smart search is still served inside the API's ~0.9 s budget; the server caches
each query embedding, so repeat searches never touch the model again. Face and
OCR keep their own `--poll` (10 s and 5 s).

`python3 -m unittest discover -s workers -p 'test_*.py' -v` runs the worker tests
(stdlib only, no models needed; it drives real sockets on 127.0.0.1).

## On-demand waking (don't burn compute on an idle queue)

`workers/ondemand.py` polls `/api/jobs/depth` and only lets a worker run when
enough work has piled up. Hysteresis (`--high` > `--low`) keeps it from
flapping, and `--drain` makes a woken worker exit by itself once the queue is
empty, so a rented GPU is released without a second decision.

```sh
# PC/laptop: run nothing until 25 OCR jobs are waiting, stop at 3
python workers/ondemand.py --key-file ~/.config/stainich/worker.key \
  --type ocr --high 25 --low 3 --cooldown 120 \
  --local ".venv/bin/python workers/ocr/worker.py --drain --poll 2"

# Colab: provision a T4 on demand, run the CLIP worker until drained, release
python workers/ondemand.py --key-file ~/.config/stainich/worker.key \
  --type clip --high 100 --low 10 --cooldown 300 \
  --colab-gpu T4 --colab-script workers/clip/worker.py \
  --colab-public-url https://<colab-reachable host> \
  --colab-args "--poll 2 --batch 4 --lease 900" --min-ccu 40
```

What the trigger guarantees:

| Situation | Behaviour |
|---|---|
| `queued < high` | nothing runs (no VM, no GPU spend) |
| `queued >= high`, balance ok, public URL set | wakes once (`colab run` = provision → run → tear down) |
| `queued >= high`, **no** `--colab-public-url` | refuses to wake and logs why (never rents an unreachable GPU) |
| run finished, queue still deep | wakes again only after that run ends (serialized, `--cooldown`) |
| `queued <= low` and nothing claimed | stops the worker / releases the VM |
| `colab usage` balance `< --min-ccu` | skips the wake and logs why |

### The server must be reachable *from Colab*

A freshly provisioned Colab VM sits on the public internet. It cannot route to
`100.x.y.z` (a mesh-VPN CGNAT range) or to a LAN address, so pointing the worker at
`STAINICH_URL=http://stainich.example:2283` only produces connect timeouts after the
GPU has already been rented. That is why `--colab-public-url` exists and why the
trigger refuses to wake without it: measured on a real Colab runtime, both
`/api/server/ping` and `/api/server/version` on the private address time out.

Two supported bridges:

1. **`--colab-public-url`** — a directly reachable URL (a tunnel or reverse proxy
   in front of Stainich). Simple, but that URL is public, so keep the scoped
   `worker.jobs` key and consider an ACL/firewall.
2. **`--colab-vpn-script` + `--colab-vpn-key-file`** — the VM joins the private
   network itself (the chosen setup here). Nothing is exposed publicly.

In VPN mode the trigger runs:

```
colab stop -s <session>                                   # clear a crashed run
colab new --gpu T4 --session <session>
colab upload -s <session> <join key>     /content/.vpnkey
colab upload -s <session> <worker key>   /content/.workerkey
colab upload -s <session> <worker.py>    /content/worker.py
colab exec   -s <session> -f <join script> --timeout 0   --env STAINICH_URL=... --env WORKER=/content/worker.py   --env WORKER_KEY_FILE=/content/.workerkey --env VPN_KEY_FILE=/content/.vpnkey
colab stop -s <session>
```

Both secrets travel as **uploaded files, never argv** (argv is world-readable on
the VM and the CLI keeps its own logs). The join script is deployment-specific and
lives outside this tree — the release guard rejects fleet identifiers in product
files. It installs a static client (no apt), starts the daemon with userspace
networking plus an outbound HTTP proxy (Colab has no `/dev/net/tun`), joins with
`file:`-prefixed key material, waits for a `100.x` address, proves
`/api/server/ping` answers through the proxy, then runs the worker as a **child**
process — a child matters, because the worker pip-installs and re-execs itself and
would otherwise kill the Colab kernel.

Create the join key in the network's admin console as **ephemeral** (nodes
disappear when the VM dies) and **reusable** (later wakes reuse it), then drop it
in place without pasting it into a chat or shell history:

```sh
nano ~/.config/stainich/vpn-authkey && chmod 600 ~/.config/stainich/vpn-authkey
```

`ondemand.py` refuses to wake while that file is missing, naming it in the log.

### Running the trigger on an always-on host

A desktop timer only fires while that desktop is awake, which is not "on demand".
Put the trigger on a small always-on box instead:

1. `uv tool install google-colab-cli` there.
2. Give it a headless credential. `gcloud` is not needed: if any machine already
   has a working `colab` login, the refresh token lives in the OS keyring under
   service `google-colab-cli`, user `oauth_token`, and becomes an ADC file
   (`{"type":"authorized_user", client_id, client_secret, refresh_token}`) at
   `~/.config/gcloud/application_default_credentials.json`, mode 600. The CLI then
   runs with `--auth adc` and never needs a browser.
3. Copy `ondemand.py`, the worker scripts, the join script and both keys (600).
4. One user unit + timer per job type, and `loginctl enable-linger <user>` so they
   start at boot without a login. `--colab-cpu` gives a CPU session (no `--gpu`),
   which is right for OCR and face detection: they need no accelerator and a CPU
   runtime spends no compute units, so only CLIP is worth a T4.

Measured on the current always-on host: a check costs ~14 MB RSS and 0.4 s of CPU,
the queue poll goes through the private network, and a full OCR/face session
provisions, joins, drains and releases in under a minute.

### Colab login (this box has no `gcloud`)

`gcloud auth application-default login` is *not* an option here: the SDK is not
installed. Use the CLI's own OAuth2 login, cached in the OS keyring
(`~/.config/colab-cli/` holds only settings/session metadata):

```sh
colab usage          # prints a URL, then asks for the code
```

Two traps, both hit in practice:

- The code is **PKCE-bound to the exact process that printed the URL**. A code
  saved for a later run dies with `invalid_grant: Invalid code verifier`.
- A partial paste gives `invalid_grant: Malformed auth code`. Paste the whole
  code, or feed it without a terminal prompt:

```sh
mkfifo -m 600 /tmp/colab-code
setsid bash -c 'exec 3<>/tmp/colab-code; exec colab usage <&3' > /tmp/colab-auth.log 2>&1 &
grep -o 'https://accounts.google.com/o/oauth2/auth?[^ ]*' /tmp/colab-auth.log   # approve this
cat ~/authorize.txt > /tmp/colab-code      # code saved with an editor, not pasted at a prompt
shred -u ~/authorize.txt && rm -f /tmp/colab-code
```

`colab usage` prints the compute-unit balance; that is also what `--min-ccu`
reads to skip waking when the balance is low.

### Unattended trigger (systemd user units)

`systemctl --user edit` runs `$EDITOR` and does **not** read a heredoc — piping
into it fails with "after editing, new contents are empty, not writing file".
Write the unit files directly instead:

```sh
cat > ~/.config/systemd/user/stainich-ondemand.service <<'EOF'
[Unit]
Description=Stainich on-demand Colab CLIP wake check
After=network-online.target

[Service]
Type=oneshot
Environment=PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin
Environment=STAINICH_URL=http://stainich.example:2283
ExecStart=%h/Projects/stainich/workers/ondemand.py \
  --key-file %h/.config/stainich/worker.key --type clip --high 100 --low 10 \
  --colab-gpu T4 --colab-public-url https://<colab-reachable host> \
  --colab-script %h/Projects/stainich/workers/clip/worker.py --min-ccu 40 --once
MemoryMax=256M
EOF

cat > ~/.config/systemd/user/stainich-ondemand.timer <<'EOF'
[Unit]
Description=Check the Stainich CLIP queue every 5 minutes
[Timer]
OnBootSec=5min
OnUnitActiveSec=5min
Persistent=true
[Install]
WantedBy=timers.target
EOF

systemctl --user daemon-reload && systemctl --user enable --now stainich-ondemand.timer
```

`ExecStart` must stay on one logical line (systemd reads a trailing `\` as a
continuation, but a shell heredoc copy-paste is easier to get wrong). The user
manager's `PATH` is minimal, which is why `colab` in `~/.local/bin` is pinned
explicitly.

### Model staging on Colab

Nothing is pre-staged on a fresh VM, so `workers/clip/worker.py` bootstraps
itself: missing `onnxruntime`/OpenCV are pip-installed (CUDA build first, CPU as
fallback) and the script re-execs, then it downloads the CLIP encoders into
`--model-dir` (default `/content/models`).

The `--*-url` defaults point at **Immich's own** `ViT-B-32__openai` ONNX export,
so `colab run --gpu T4 workers/clip/worker.py` works with no model flags at all:

| Flag | Default source | Size |
|---|---|---|
| `--image-model-url` | `immich-app/ViT-B-32__openai/visual/model.onnx` | 351 MB |
| `--text-model-url` | `immich-app/ViT-B-32__openai/textual/model.onnx` | 254 MB |
| `--vocab-url` | `immich-app/ViT-B-32__openai/textual/vocab.json` | 862 KB |
| `--merges-url` | `immich-app/ViT-B-32__openai/textual/merges.txt` | 525 KB |

**Why this export and no other.** The embedding space has to be the one Immich's
ML container produces, or the vectors are unrelated to the library's and smart
search ranks noise. The previous default was `Xenova/clip-vit-base-patch32`
**quantised**, which is a different checkpoint with different preprocessing: the
same photo scored cosine **−0.01** against Immich's vector for it, where this one
scores **0.999**. Both towers must come from the one checkpoint — a visual encoder
from one export and a textual encoder from another match nothing at all.

The export's own `visual/preprocess_cfg.json` is what the image path implements:
`{"size": [224, 224], "interpolation": "bicubic", "resize_mode": "shortest",
mean/std = CLIP's}`, so the resize is **bicubic** (not `INTER_AREA`), then a
centre crop, then CLIP mean/std. The textual tower there declares a single
`int32` input, which is why the worker reads the dtypes and any extra inputs
(`attention_mask`) off the model instead of assuming `int64`.

Staged files carry the model key (`vit-b-32-openai-visual.onnx`,
`vit-b-32-openai-textual.onnx`, `…-vocab.json`, `…-merges.txt`) so a
`--model-dir` left over from the Xenova export is never silently reused, and an
explicit `--image-model`/`--text-model`/`--vocab`/`--merges` is used verbatim.
The repo also ships `fp16/` and `rknpu/` variants; the worker casts the image
blob to whatever dtype the loaded graph declares, so pointing a flag at
`visual/fp16/model.onnx` halves the download without touching the code.

Inference runs on **onnxruntime**, not OpenCV DNN: `cv2.dnn` cannot import a real
CLIP export (the dynamic `Shape` nodes fail with "parse error") and its blobs are
float-only while the text encoder wants integer token ids. OpenCV is still used to
decode and resize images.

Only 512-d floats reach the server, but not just any ViT-B/32 export will do: the
vectors have to be in Immich's space, so override the URLs (or
`CLIP_IMAGE_MODEL_URL` etc.) only with another export of the *same* checkpoint.

### The other workers on Colab

The three ML workers self-bootstrap (pip install, then re-exec, guarded against a
loop), so a fresh VM needs nothing staged:

| Type | Script | Needs | Flags that matter |
|---|---|---|---|
| `clip` | `workers/clip/worker.py` | 351 + 254 MiB encoders (default URLs) | `--drain`, `--poll 2` |
| `clip-text` only | same script | the 254 MiB textual encoder | `--types clip-text --drain --poll 1` |
| `ocr` | `workers/ocr/worker.py` | `rapidocr-onnxruntime` only (bundles ~15 MB of models) | `--drain` |
| `face` | `workers/face/worker.py` | YuNet (default URL, ~230 KB) | `--mode detect --drain` |
| `face-embed` | same script | ArcFace 512-d ONNX (**no default** in code; pass a URL) | `--mode embed --embed-model-url <url> --drain` |

The thumb worker is not one of them: it needs no model and no Python packages, so
it belongs on whichever machine has `ffmpeg` — a laptop, or the always-on host
under a systemd timer with `--once`.

Measured on real Colab runtimes: OCR installed in ~8 s and read an invoice image
correctly; face detect fetched YuNet and found 3 faces in 3 s. A face-embed session installed onnxruntime,
pulled a 167 MiB ArcFace model in 2 s and stored 3 vectors (2048 bytes each).

The ArcFace weights have no default because the upstream licence is
non-commercial. That is fine for a personal server: point `--embed-model-url` at a
build you are entitled to use, and the worker stages it into `--embed-model` on the
VM. The always-on host's `face-embed` unit uses a public mirror for exactly that
reason. Running them needs
the mesh-VPN session form, because the trigger uploads more than one file:

```sh
colab new --session stainich-ocr                       # no --gpu: OCR is CPU work
colab upload -s stainich-ocr <join key>   /content/.vpnkey
colab upload -s stainich-ocr <worker key> /content/.workerkey
colab upload -s stainich-ocr workers/ocr/worker.py /content/ocr_worker.py
colab exec -s stainich-ocr -f <join script> --timeout 0 \
  --env STAINICH_URL=<private url> --env WORKER=/content/ocr_worker.py \
  --env WORKER_KEY_FILE=/content/.workerkey --env VPN_KEY_FILE=/content/.vpnkey \
  --env 'WORKER_ARGS=--drain --poll 1'
colab stop -s stainich-ocr
```

`ondemand.py` arms this same shape for a fixed `--colab-script`; point it at the
worker for the `--type` you want to drive (`--type ocr --colab-script
workers/ocr/worker.py`, etc.). Only the CLIP worker needs the GPU.

One thing to know before re-running face jobs: landmarks stored by older builds
are wrong (see the commit that fixed absolute YuNet coordinates), so a `face`
backfill must run again for embeddings to be meaningful. Re-queueing now works,
which is what the `applied` fix in the store unlocked.
