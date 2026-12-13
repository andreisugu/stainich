# Search

Three different things answer to "search" in Stainich, and they have very
different costs.

## 1. Metadata search — `POST /api/search/metadata`

SQLite FTS5 over one text row per asset: file name, mime type, media type,
description, city, state, country, camera make and model, lens, and any OCR text
the worker has produced. Query text becomes an AND of prefix terms
(`"screenshot"*`), so `sunset beach` finds an asset whose indexed text holds
both.

Coverage is the honest caveat: on a 221k library, descriptions exist for 1.5% of
assets (3,260), city for 5.9%, camera make for 21%. Everything else is a file
name. That is why "beach" returns one photo and "screenshot" returns thirty
thousand.

The full-text predicate is an id set, and the `idx_assets_id_owner_vis` index
carries visibility and the date so the count and the page never open a table
page per hit: a 30k-hit query costs 0.4 s, a 139k-hit query 2–3 s. Without that
index the same queries measured 8 s and 53 s.

## 2. OCR text — the `ocr` worker job

The server does not read text off images. A worker does, and posts lines back;
they are stored in `asset_ocr` and folded into the FTS row for that asset, so
recognised text is searchable through metadata search with no second index.

`tools/worker/stainich_worker.py` implements it with RapidOCR, no GPU and no
torch. Cost is mostly the number of text boxes: a sparse screenshot is 0.2 s, a
dense one with two hundred lines is 3–8 s, because every box is a recognition
pass.

## 3. Smart search — `POST /api/search/smart`

Text and image embeddings from CLIP (512 dims for ViT-B-32) compared by cosine.
Two halves:

- **image embeddings** (`clip` jobs) into `asset_embeddings`, float32,
  2 KB each — 453 MB for a full library;
- **query embeddings** (`clip-text` jobs) cached in `clip_text_embeddings`.

Streaming 453 MB per query is not answerable under a 192 MB cap, so
`stainich clip-index` also writes `clip_index`: the same vectors quantised to
512 B and tagged with their nearest centroid, plus the centroids themselves.
A query scores 1k–4k centroids and then reads eight buckets — around 1.7k
candidates instead of the whole library. Until the index exists, smart search
scans the float32 vectors: correct, slow, fine for a small library.

A query with no cached embedding enqueues a `clip-text` job and waits 900 ms for
a worker to answer; if none does, it falls back to metadata search. That wait is
why the first search of a new phrase feels slower than the second.

`clip` and `clip-text` must use the same checkpoint. `--clip-model` and
`--clip-pretrained` on the worker control both.

## What the server does not do

No models, no transcoding, no thumbnails for search. Everything expensive is a
job, and the queue is the only thing that couples the two sides:

```
worker: POST /api/jobs/claim {types:["ocr","clip"], limit, leaseSeconds}
        GET  /api/jobs/{id}/image?size=preview        (or the original, if local)
        POST /api/jobs/{id}/result {claimToken, result}
        POST /api/jobs/{id}/fail   {claimToken, error}   (retried 5 times)
admin:  POST /api/jobs/backfill {type, limit}            queue what is missing
```

See `tools/worker/README.md` for running one.
