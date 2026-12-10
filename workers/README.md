# PicLite workers

Immich's ML service has three task groups — facial recognition, OCR and CLIP.
PicLite runs the same three as **offloaded workers**: the VM only stores a job
queue and applies results, while the inference runs on your PC, laptop or a
Colab GPU session. Nothing model-sized lands on the 1 vCPU / 128 MiB server.

| Worker | Directory | Job types | Model (on the worker) | Result |
|---|---|---|---|---|
| Face detection | `face/` | `face` | YuNet ONNX, 228 KB | boxes + 5 landmarks → `asset_faces` |
| Face recognition | `face/` | `face-embed` | ArcFace `w600k_r50` (~166 MB) | 512-d embeddings → people clustering |
| OCR | `ocr/` | `ocr` | RapidOCR (ONNX, ~15 MB) | text → search index |
| CLIP | `clip/` | `clip`, `clip-text` | CLIP ViT-B/32 (visual + textual) | smart search |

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

# CLIP (bring visual.onnx, textual.onnx, vocab.json, merges.txt)
.venv/bin/python clip/worker.py --image-model ~/models/visual.onnx \
  --text-model ~/models/textual.onnx --vocab ~/models/vocab.json --merges ~/models/merges.txt
```

Every worker takes `PICLITE_URL`, `PICLITE_KEY`/`PICLITE_KEY_FILE`, `--lease`,
`--batch`, `--poll` and `--once`. The CLIP worker polls fast (0.3 s) so a smart
search can be answered inside the API's ~0.9 s budget; the server caches each
query embedding, so repeat searches never touch the model again.

## On-demand waking (don't burn compute on an idle queue)

`workers/ondemand.py` polls `/api/jobs/depth` and only lets a worker run when
enough work has piled up. Hysteresis (`--high` > `--low`) keeps it from
flapping, and `--drain` makes a woken worker exit by itself once the queue is
empty, so a rented GPU is released without a second decision.

```sh
# PC/laptop: run nothing until 25 OCR jobs are waiting, stop at 3
python workers/ondemand.py --key-file ~/.config/piclite/worker.key \
  --type ocr --high 25 --low 3 --cooldown 120 \
  --local ".venv/bin/python workers/ocr/worker.py --drain --poll 2"

# Colab: provision a T4 on demand, run the CLIP worker until drained, release
python workers/ondemand.py --key-file ~/.config/piclite/worker.key \
  --type clip --high 100 --low 10 --cooldown 300 \
  --colab-gpu T4 --colab-script workers/clip/worker.py \
  --colab-args "--poll 2 --batch 4 --lease 900" --min-ccu 40
```

What the trigger guarantees:

| Situation | Behaviour |
|---|---|
| `queued < high` | nothing runs (no VM, no GPU spend) |
| `queued >= high`, balance ok | wakes once (`colab run` = provision → run → tear down) |
| run finished, queue still deep | wakes again only after that run ends (serialized, `--cooldown`) |
| `queued <= low` and nothing claimed | stops the worker / releases the VM |
| `colab usage` balance `< --min-ccu` | skips the wake and logs why |

### Credentials

There is no key to paste: the Colab CLI authenticates with **OAuth2** on first
use (browser, cached in your user profile), and `--auth adc` accepts
Application Default Credentials for headless boxes:

```sh
gcloud auth application-default login \
  --scopes=openid,https://www.googleapis.com/auth/cloud-platform,https://www.googleapis.com/auth/userinfo.email,https://www.googleapis.com/auth/colaboratory
```

The worker's own credential stays the scoped `worker.jobs` PicLite API key —
the Colab VM only ever sees that key (pass it with `--key`/`PICLITE_KEY` in the
forwarded args), never your Google credentials.

### Model staging on Colab

Nothing is pre-staged on a fresh VM, so `workers/clip/worker.py` bootstraps
itself: missing `onnxruntime`/OpenCV are pip-installed and the script re-execs,
then it downloads the CLIP encoders from the `--*-url` flags
(`CLIP_IMAGE_MODEL_URL`, `CLIP_TEXT_MODEL_URL`, `CLIP_VOCAB_URL`,
`CLIP_MERGES_URL`) into `--model-dir` (default `/content/models`).

### Where to log in / where to run the poller

The OAuth login must happen **where the `colab` CLI runs**, and the CLI caches
the token in the OS keyring (`~/.config/colab-cli/sessions.json` only holds
session metadata).

| Host | Login | Notes |
|---|---|---|
| Your desktop/laptop | `colab usage` once → browser → keyring holds the token | simplest; the poller only runs while the machine is awake |
| A headless VM | **do not log in there** — copy ADC instead | always-on trigger, no browser needed |

Headless setup (recommended for an unattended trigger, e.g. on the idle free VM):

```sh
# on the desktop, once (browser opens here)
gcloud auth application-default login \
  --scopes=openid,https://www.googleapis.com/auth/cloud-platform,https://www.googleapis.com/auth/userinfo.email,https://www.googleapis.com/auth/colaboratory

# copy the refreshable credential to the VM (secret: 600, never synced/committed)
install -m600 ~/.config/gcloud/application_default_credentials.json \
  vm:~/.config/gcloud/application_default_credentials.json
```

Then run the trigger there with `--colab-auth adc`, which emits
`colab --auth adc run --gpu T4 …`. Keep the poller off the PicLite VM when you
can — that box is 1 vCPU/1 GiB and stays single-purpose; the trigger only needs
`ondemand.py`, the worker script, a `worker.jobs` key and the ADC file.
