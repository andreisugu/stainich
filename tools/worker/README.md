# Stainich worker

Model work runs on another machine. The server owns the library, the search
index and the queue; it does not run models, because it runs under a 192 MB cap
on a two-core box and a CLIP model alone is 350 MB.

`stainich_worker.py` drains that queue from anywhere with network access:

| job type | what the worker does | what the server keeps |
|---|---|---|
| `ocr` | finds text in an image | `asset_ocr`, folded into the search index |
| `clip` | image embedding | `asset_embeddings` |
| `clip-text` | embedding of a search query | cached, so a repeated query is free |

Face detection and face embedding are separate (`face`, `face-embed`); this
script refuses those types rather than failing them silently.

## Setup

```bash
uv venv -p 3.12 ~/.local/share/stainich-ocr
uv pip install --python ~/.local/share/stainich-ocr/bin/python rapidocr-onnxruntime pillow
```

That is the OCR half and it has no torch dependency. For the CLIP half:

```bash
uv pip install --python ~/.local/share/stainich-ocr/bin/python open_clip_torch torch Pillow
```

The worker needs an API key with the `worker.jobs` permission:

```bash
stainich apikey create --label ocr-worker --permissions worker.jobs
```

## Running

Backfill every image that has no OCR result yet, then drain the queue:

```bash
~/.local/share/stainich-ocr/bin/python tools/worker/stainich_worker.py \
  --base http://stainich.example:2283 --key-file ~/stainich.key \
  --types ocr --backfill ocr --concurrency 4 --until-empty
```

Embeddings for smart search, after the images are fetched:

```bash
stainich_worker.py ... --types clip --backfill clip --concurrency 4
```

Then build the index the queries actually use:

```bash
sudo -u stainich /opt/stainich/bin/stainich clip-index
```

Smart search scans the float32 vectors when no index exists, which is correct
but seconds per query on a large library. `clip-index` is minutes, once.

## A fleet, not one worker

Threads share the interpreter, so a worker's ceiling is its own process. For a
whole library, run a small fleet instead of one big worker: two OCR workers, two
image-embedding workers, and one tiny watcher that answers query embeddings the
moment the app asks for them.

```bash
# 2x: images -> OCR text
stainich_worker.py ... --types ocr --backfill ocr --concurrency 2

# 2x: images -> embeddings
stainich_worker.py ... --types clip --backfill clip --concurrency 2

# 1x: search queries -> embeddings, so the first search of a new phrase is fast
stainich_worker.py ... --types clip-text --watch
```

Without that watcher, a new query waits 900 ms and falls back to text search,
because the query job sits behind thousands of image jobs.

## Notes

- `--concurrency` trades server load for speed. The server renders previews on
  demand, so the first pass over a library is also a storage pass; four
  concurrent workers keep a two-core host busy without starving the API.
- Results are applied inside one transaction per job, so a killed worker loses
  at most the jobs it had claimed. Those come back after their lease expires.
- A failed job is retried five times, then parked as `failed` — a missing
  original is common in an imported library and must not block the queue.
- Query embeddings and image embeddings only share a space when they come from
  the same checkpoint. Keep `--clip-model` and `--clip-pretrained` identical on
  both sides.
