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
