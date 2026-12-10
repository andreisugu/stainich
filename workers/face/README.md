# PicLite face worker (lightweight)

Offloads face detection to a normal PC or laptop. The PicLite VM stays a
lightweight control plane: it only stores a few queue rows and applies results.

## Footprint
- `opencv-python-headless` + numpy (installed on the worker, not the server)
- YuNet ONNX model: **228 KB**
- CPU only. No PyTorch, CUDA, Redis, or extra daemon on the server.
- Worker is idle-sleeping when the queue is empty; one image in memory at a time.

## Setup (on the worker machine)
```sh
./setup.sh                       # venv + OpenCV + YuNet model
```

Create a **scoped** API key on the server (never a full-access key):
```sh
piclite apikey add --config /etc/piclite/config.yml \
  --email andreisugu@gmail.com --name face-worker --permissions worker.jobs
```
Store the printed secret in a `chmod 600` file on the worker. It is the only
credential used; nothing is printed by the worker.

## Run
```sh
export PICLITE_URL=http://100.64.0.10:2283
export PICLITE_KEY_FILE=/path/to/key   # or PICLITE_KEY=...
.venv/bin/python worker.py
```

Useful flags: `--batch 8`, `--size thumbnail` (250 px, faster) or
`--size preview` (1440 px, more accurate for small faces), `--min-score 0.5`,
`--poll 5`, `--input-size 640` (inference canvas), `--once` (one batch then exit).

Two implementation details worth knowing before changing the detector:
- Every image is letterboxed onto a **fixed-size canvas**. Calling
  `setInputSize()` with each image's native size leaks OpenCV graph buffers
  (~500 MB after a few hundred photos); a fixed canvas stays at ~60 MB.
- OpenCV 5.x `FaceDetectorYN` returns **`[x, y, width, height, ...]`** with
  landmarks relative to the box origin, despite older docs describing
  `x1,y1,x2,y2`. A misread box silently produces garbage coordinates.

## Queue API
Scoped worker endpoints (`worker.jobs` permission):
- `POST /api/jobs/claim` — `{workerId, types:["face"], limit}` → leased jobs
- `POST /api/jobs/{id}/result` — `{workerId, result}` (JSON array of boxes)
- `POST /api/jobs/{id}/fail` — `{workerId, error}` (requeues up to 3 attempts)
- `POST /api/jobs/heartbeat` — `{workerId}` (renews 5-minute leases)
- `GET /api/jobs/{id}/image?size=preview` — worker inference input
- `GET /api/jobs/stats` — queue depth

Admin endpoints:
- `POST /api/jobs/enqueue` — `{type:"face", assetIds:[...]}` (max 1000)
- `GET /api/jobs/status` — counts by status

## Result format
The worker returns normalized boxes relative to the image it fetched:
```json
[{"x1":0.12,"y1":0.20,"x2":0.31,"y2":0.40,"score":0.94}]
```
PicLite scales them to the asset's real dimensions and inserts `asset_faces`
rows with `source_type='machine-learning'` and `person_id=NULL`, so the app's
"unassigned faces" flow can assign them to people.

## Safety
- Leases expire after 5 minutes; a crashed worker's jobs return to the queue.
- Results are applied exactly once (`applied` flag) inside one transaction.
- Jobs dedupe on `(type, asset_id)`; re-enqueueing never creates duplicates.
