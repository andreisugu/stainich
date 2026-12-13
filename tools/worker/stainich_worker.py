#!/usr/bin/env python3
"""Stainich offloaded worker: OCR and CLIP jobs on a machine that is not the server.

The server owns the library and the search index but refuses to run models: it
lives under a 192M memory cap. This script drains the job queue from anywhere
that has network access to the server, does the model work, and posts the
results back. Nothing here talks to storage; the server hands out previews.

    # backfill: queue every image that has no OCR result yet, then drain it
    stainich_worker.py --base http://stainich.example:2283 --key-file ~/stainich.key \\
        --types ocr --backfill ocr --concurrency 6 --until-empty

Types implemented here: ocr, clip, clip-text. Face detection lives elsewhere;
claiming "face" from this script is refused rather than failed silently.

image embeddings (clip) and query embeddings (clip-text) must come from the
same model, otherwise the vectors are not comparable and smart search ranks
noise. Keep --clip-model/--clip-pretrained identical on both sides.

A worker that can reach the storage backend directly should say so with
--storage-base: reading the original from the NAS costs milliseconds on a LAN,
where making the server render a preview of every asset costs seconds and puts
image decoding on the one machine that must stay small. The API stays the
fallback, so a worker on a laptop still works without storage access.
"""

from __future__ import annotations

import argparse
import base64
import json
import math
import os
import signal
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

STOP = threading.Event()


# --------------------------------------------------------------------------
# HTTP
# --------------------------------------------------------------------------


class Client:
    def __init__(self, base: str, key: str, timeout: float = 300.0, retries: int = 8) -> None:
        self.base = base.rstrip("/")
        self.key = key
        self.timeout = timeout
        self.retries = retries

    def _send(self, path: str, payload=None, method: str | None = None) -> bytes:
        url = self.base + path
        data = None
        headers = {"x-api-key": self.key, "accept": "application/json"}
        if payload is not None:
            data = json.dumps(payload).encode()
            headers["content-type"] = "application/json"
        req = urllib.request.Request(url, data=data, headers=headers,
                                     method=method or ("POST" if data else "GET"))
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            return resp.read()

    def _request(self, path: str, payload=None, method: str | None = None):
        # A restart, a tailnet blip or a 502 must not end an overnight run: the
        # server comes back in seconds and every call here is safe to repeat.
        delay = 1.0
        for attempt in range(self.retries):
            try:
                body = self._send(path, payload, method)
                return json.loads(body) if body else {}
            except urllib.error.HTTPError as exc:
                if exc.code < 500 or attempt == self.retries - 1:
                    raise
            except (urllib.error.URLError, TimeoutError, ConnectionError):
                if attempt == self.retries - 1:
                    raise
            if STOP.wait(delay):
                raise SystemExit("stopping")
            delay = min(delay * 2, 30.0)
        raise RuntimeError("unreachable")

    def get(self, path: str):
        return self._request(path)

    def post(self, path: str, payload):
        return self._request(path, payload)

    def image(self, path: str) -> bytes:
        return self._send(path)

    def asset_path(self, asset_id: str) -> str:
        detail = self.get("/api/assets/%s" % asset_id)
        return detail.get("originalPath") or ""


class StorageClient:
    """Direct WebDAV reads of the original file, for a worker on the LAN.

    Immich-shaped libraries store one file per asset under a path the server
    knows, so the worker asks the API for that path and does the transfer
    itself. A local read is about a thousand times faster than asking the server
    to decode a preview, and it keeps the decode off the capped host.
    """

    def __init__(self, base: str, user: str, password: str, max_bytes: int,
                 timeout: float = 120.0) -> None:
        self.base = base.rstrip("/")
        self.auth = base64.b64encode(("%s:%s" % (user, password)).encode()).decode()
        self.max_bytes = max_bytes
        self.timeout_seconds = timeout

    def fetch(self, path: str) -> bytes:
        quoted = urllib.parse.quote(path)
        req = urllib.request.Request(self.base + "/" + quoted,
                                     headers={"Authorization": "Basic " + self.auth})
        with urllib.request.urlopen(req, timeout=self.timeout_seconds) as resp:
            data = resp.read(self.max_bytes + 1)
        if len(data) > self.max_bytes:
            raise ValueError("original exceeds %d bytes" % self.max_bytes)
        return data


# --------------------------------------------------------------------------
# OCR
# --------------------------------------------------------------------------


def downscale(data: bytes, max_side: int) -> bytes:
    """Re-encode to a bounded JPEG: OCR and CLIP do not need 12 megapixels, and
    a 4K original makes every quad in the detector slower for no recall."""
    from io import BytesIO

    from PIL import Image, UnidentifiedImageError

    try:
        with Image.open(BytesIO(data)) as img:
            img.draft("RGB", (max_side, max_side))
            img.thumbnail((max_side, max_side))
            flat = img.convert("RGB")
    except UnidentifiedImageError:
        return data
    out = BytesIO()
    flat.save(out, "JPEG", quality=90)
    return out.getvalue()


class OcrEngine:
    """RapidOCR over onnxruntime: no torch, no system packages, ~200 ms/image."""

    def __init__(self, min_confidence: float) -> None:
        try:
            from rapidocr_onnxruntime import RapidOCR
        except ImportError as exc:  # pragma: no cover - setup error
            raise SystemExit(
                "rapidocr-onnxruntime is missing; install it with\n"
                "  uv pip install rapidocr-onnxruntime pillow"
            ) from exc
        # One engine per thread: sharing a single onnxruntime session across
        # threads serialises inference, which turns eight workers into one.
        self.local = threading.local()
        self.first = self._new_engine()
        self.min_confidence = min_confidence

    def _engine(self):
        engine = getattr(self.local, "engine", None)
        if engine is None:
            engine = self.first if self._claimed_first() else self._new_engine()
            self.local.engine = engine
        return engine

    @staticmethod
    def _new_engine():
        # One onnxruntime thread per session: the pool is the outer thread count,
        # and letting each session spawn its own threads makes them thrash.
        from rapidocr_onnxruntime import RapidOCR

        return RapidOCR(intra_op_num_threads=1)

    def _claimed_first(self) -> bool:
        if getattr(self.local, "used_first", False):
            return False
        self.local.used_first = True
        return True

    def run(self, image_bytes: bytes) -> str:
        from io import BytesIO

        from PIL import Image

        with Image.open(BytesIO(image_bytes)) as img:
            width, height = img.size
        result, _ = self._engine()(image_bytes)
        lines = []
        for box, text, score in result or []:
            if float(score) < self.min_confidence or not text.strip():
                continue
            xs = [float(point[0]) for point in box]
            ys = [float(point[1]) for point in box]
            lines.append({
                "text": text.strip(),
                "x1": round(min(xs) / width, 5),
                "y1": round(min(ys) / height, 5),
                "x2": round(max(xs) / width, 5),
                "y2": round(max(ys) / height, 5),
                "confidence": round(float(score), 4),
            })
        # Immich draws the boxes and feeds the text to full-text search, so the
        # joined text is what has to read well: lines in reading order.
        lines.sort(key=lambda line: (round(line["y1"], 2), line["x1"]))
        text = "\n".join(line["text"] for line in lines)
        return json.dumps({"text": text, "lines": lines})


# --------------------------------------------------------------------------
# CLIP
# --------------------------------------------------------------------------


class ClipEngine:
    """open_clip image and text encoders, loaded once and shared across threads.

    The model matters more than the speed: image vectors and text vectors only
    share a space when they come from the same checkpoint.
    """

    def __init__(self, model_name: str, pretrained: str) -> None:
        try:
            import open_clip
            import torch
        except ImportError as exc:  # pragma: no cover - setup error
            raise SystemExit(
                "open_clip is missing; install it with\n"
                "  uv pip install open_clip_torch torch Pillow"
            ) from exc
        self.torch = torch
        self.open_clip = open_clip
        self.model, _, self.preprocess = open_clip.create_model_and_transforms(
            model_name, pretrained=pretrained)
        self.model.eval()
        self.tokenizer = open_clip.get_tokenizer(model_name)
        self.model_name = model_name
        self.pretrained = pretrained

    def _encode(self, tensor):
        torch = self.torch
        # No lock: each thread gets its own forward pass and torch releases the
        # GIL there. A shared lock made four workers behave like one.
        with torch.no_grad():
            features = self.model.encode_image(tensor)
            norm = features.norm(dim=-1, keepdim=True)
            if not bool(torch.isfinite(norm)) or float(norm.item()) == 0.0:
                # A blank or undecodable image normalises to NaN, and NaN is not
                # JSON: the server rejects the result with a 400 and the job is
                # lost. Fail it here, with a reason.
                raise ValueError("degenerate image embedding")
            features = features / norm
        vector = features[0].tolist()
        if not all(math.isfinite(x) for x in vector):
            raise ValueError("non-finite image embedding")
        return vector

    def image(self, image_bytes: bytes) -> str:
        from io import BytesIO

        from PIL import Image

        with Image.open(BytesIO(image_bytes)) as img:
            tensor = self.preprocess(img.convert("RGB")).unsqueeze(0)
        return json.dumps({"embedding": self._encode(tensor),
                           "model": self.model_name, "pretrained": self.pretrained})

    def text(self, query: str) -> str:
        tokens = self.tokenizer([query])
        torch = self.torch
        with torch.no_grad():
            features = self.model.encode_text(tokens)
            features = features / features.norm(dim=-1, keepdim=True)
        vector = features[0].tolist()
        if not all(math.isfinite(x) for x in vector):
            raise ValueError("non-finite text embedding")
        return json.dumps({"embedding": vector,
                           "model": self.model_name, "pretrained": self.pretrained})


# --------------------------------------------------------------------------
# Job loop
# --------------------------------------------------------------------------


class Worker:
    def __init__(self, client: Client, args) -> None:
        self.client = client
        self.args = args
        self.worker_id = args.worker_id
        self.storage = (StorageClient(args.storage_base, args.storage_user,
                                      args.storage_pass, args.max_image_bytes)
                        if args.storage_base else None)
        self.ocr = OcrEngine(args.min_confidence) if "ocr" in args.types else None
        self.clip = (ClipEngine(args.clip_model, args.clip_pretrained)
                     if {"clip", "clip-text"} & set(args.types) else None)
        self.counts = {"done": 0, "failed": 0, "lost": 0}
        self.started = time.time()
        self.reported = 0

    # -- one job -----------------------------------------------------------

    def handle(self, job: dict) -> None:
        job_id = job["id"]
        job_type = job["type"]
        try:
            payload = self._result_for(job_type, job)
        except urllib.error.HTTPError as exc:
            # The asset was deleted or is unreadable: a retry cannot help.
            self._fail(job, "asset unavailable: HTTP %s" % exc.code)
            return
        except Exception as exc:  # noqa: BLE001 - worker must survive a bad asset
            self._fail(job, "%s: %s" % (type(exc).__name__, exc))
            return
        try:
            self.client.post("/api/jobs/%s/result" % job_id, {
                "workerId": self.worker_id,
                "claimToken": job["claimToken"],
                "result": payload,
            })
            self.counts["done"] += 1
        except urllib.error.HTTPError as exc:
            if exc.code == 409:
                self.counts["lost"] += 1
                return
            # 4xx means the server refused this result; retrying forever would
            # just spin, and crashing the pool would stop the other jobs.
            detail = exc.read().decode("utf-8", "replace")[:200]
            self.counts["failed"] += 1
            print("rejected %s %s: HTTP %s %s" % (
                job_type, job["assetId"][:8], exc.code, detail), flush=True)

    def _image(self, job: dict, max_side: int = 0) -> bytes:
        """Original straight from storage when reachable, server preview otherwise.

        max_side trims the image for the model that reads it: OCR wants a
        bounded JPEG, CLIP resizes to 224 anyway and should not pay for an
        encode it throws away.
        """
        if self.storage is not None:
            try:
                path = self.client.asset_path(job["assetId"])
                if path:
                    raw = self.storage.fetch(path)
                    return downscale(raw, max_side) if max_side else raw
            except Exception as exc:  # noqa: BLE001 - fall back to the server
                print("storage miss %s: %s" % (job["assetId"][:8], exc), flush=True)
        return self.client.image("/api/jobs/%s/image?size=preview" % job["id"])

    def _result_for(self, job_type: str, job: dict) -> str:
        if job_type == "ocr":
            return self.ocr.run(self._image(job, self.args.image_max_side))
        if job_type == "clip":
            return self.clip.image(self._image(job))
        if job_type == "clip-text":
            detail = self.client.get("/api/jobs/%s" % job["id"])
            query = (detail.get("payload") or {}).get("query") or ""
            if not query.strip():
                raise ValueError("clip-text job carries no query")
            return self.clip.text(query)
        raise ValueError("this worker does not implement %r" % job_type)

    def _fail(self, job: dict, message: str) -> None:
        self.counts["failed"] += 1
        print("fail %s %s: %s" % (job["type"], job["assetId"][:8], message), flush=True)
        try:
            self.client.post("/api/jobs/%s/fail" % job["id"], {
                "workerId": self.worker_id,
                "claimToken": job["claimToken"],
                "error": message[:500],
            })
        except urllib.error.HTTPError:
            self.counts["lost"] += 1

    # -- loops -------------------------------------------------------------

    def drain(self, stop_when_empty: bool) -> None:
        pool = ThreadPoolExecutor(max_workers=self.args.concurrency)
        try:
            while not STOP.is_set():
                jobs = self.client.post("/api/jobs/claim", {
                    "workerId": self.worker_id,
                    "types": self.args.types,
                    "limit": self.args.batch,
                    "leaseSeconds": self.args.lease,
                }).get("jobs") or []
                if not jobs:
                    if self.args.watch:
                        STOP.wait(self.args.idle_sleep)
                        continue
                    print("queue empty after %d jobs (%.1f min)" % (
                        self.counts["done"], (time.time() - self.started) / 60), flush=True)
                    return
                list(pool.map(self.handle, jobs))
                done = self.counts["done"]
                if done - self.reported >= 50:
                    self.reported = done
                    print("progress %d done, %d failed, %d lost, %.1f jobs/min" % (
                        done, self.counts["failed"], self.counts["lost"],
                        done / max((time.time() - self.started) / 60, 0.01)), flush=True)
                if not stop_when_empty:
                    return
        finally:
            pool.shutdown(wait=True)

    def depth(self, job_type: str) -> int:
        reply = self.client.get("/api/jobs/depth")
        for row in reply.get("types") or []:
            if row.get("type") == job_type:
                return int(row.get("queued") or 0)
        return 0

    def stock(self, job_type: str) -> None:
        """Queue until the backlog is deep enough to drain without stalling.

        One 500-job batch at a time made the worker alternate between a slow
        anti-join over the whole library and a handful of jobs, and two workers
        on the same type spent most of their time queueing each other's work.
        """
        try:
            depth = self.depth(job_type)
        except urllib.error.HTTPError:
            depth = 0
        if depth >= self.args.queue_depth:
            return
        while not STOP.is_set():
            queued, remaining = self.backfill(job_type)
            depth += queued
            if queued == 0 or remaining <= 0 or depth >= self.args.queue_depth:
                return

    def backfill(self, job_type: str) -> tuple[int, int]:
        """Queue one bounded batch and report (queued, still missing)."""
        reply = self.client.post("/api/jobs/backfill",
                                 {"type": job_type, "limit": self.args.backfill_limit})
        queued = int(reply.get("queued") or 0)
        remaining = int(reply.get("remaining") or 0)
        print("backfill %s: queued %d, %d still missing" % (job_type, queued, remaining),
              flush=True)
        return queued, remaining


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--base", default=os.environ.get("STAINICH_BASE", "http://localhost:2283"))
    parser.add_argument("--key-file", default=os.environ.get("STAINICH_KEY_FILE") or os.environ.get("PICLITE_KEY_FILE"))
    parser.add_argument("--key", default=os.environ.get("STAINICH_API_KEY") or os.environ.get("PICLITE_API_KEY"))
    parser.add_argument("--worker-id", default=os.environ.get("STAINICH_WORKER_ID", "stainich-worker"))
    parser.add_argument("--types", default="ocr",
                        help="comma separated: ocr, clip, clip-text")
    parser.add_argument("--backfill", metavar="TYPE",
                        help="queue every asset missing a TYPE result before draining")
    parser.add_argument("--backfill-limit", type=int, default=500)
    parser.add_argument("--queue-depth", type=int, default=4000,
                        help="keep this many jobs queued per type before draining")
    parser.add_argument("--batch", type=int, default=8)
    parser.add_argument("--concurrency", type=int, default=4)
    parser.add_argument("--lease", type=int, default=300)
    parser.add_argument("--until-empty", action="store_true")
    parser.add_argument("--watch", action="store_true",
                        help="keep polling an empty queue instead of exiting; use for clip-text")
    parser.add_argument("--idle-sleep", type=float, default=3.0)
    parser.add_argument("--min-confidence", type=float, default=0.3)
    parser.add_argument("--storage-base", default=os.environ.get("STAINICH_STORAGE_BASE"),
                        help="WebDAV base URL reachable from this machine, e.g. http://192.0.2.10:8080")
    parser.add_argument("--storage-user", default=os.environ.get("STAINICH_STORAGE_USER"))
    parser.add_argument("--storage-pass", default=os.environ.get("STAINICH_STORAGE_PASS"))
    parser.add_argument("--max-image-bytes", type=int, default=64 << 20)
    parser.add_argument("--image-max-side", type=int, default=1600)
    parser.add_argument("--clip-model", default="ViT-B-32")
    parser.add_argument("--clip-pretrained", default="laion2b_s34b_b79k")
    args = parser.parse_args()

    args.types = [t.strip() for t in args.types.split(",") if t.strip()]
    unimplemented = set(args.types) - {"ocr", "clip", "clip-text"}
    if unimplemented:
        parser.error("not implemented here: %s" % ", ".join(sorted(unimplemented)))

    key = args.key
    if not key and args.key_file:
        with open(os.path.expanduser(args.key_file), encoding="utf-8") as handle:
            key = handle.read().strip()
    if not key:
        parser.error("--key, --key-file or STAINICH_API_KEY is required")

    signal.signal(signal.SIGINT, lambda *_: STOP.set())
    signal.signal(signal.SIGTERM, lambda *_: STOP.set())

    worker = Worker(Client(args.base, key), args)
    if args.watch and args.backfill:
        parser.error("--watch and --backfill are different jobs")
    if args.backfill:
        # Queueing the whole queue at once would put 200k rows in the jobs table
        # before the first result lands; interleaving keeps progress visible.
        while not STOP.is_set():
            worker.stock(args.backfill)
            worker.drain(stop_when_empty=True)
            if worker.depth(args.backfill) == 0:
                queued, _ = worker.backfill(args.backfill)
                if queued == 0:
                    break
    else:
        # --watch is "never exit on an empty queue", which implies looping after
        # a batch as well; without it the watcher stops at the first job.
        worker.drain(stop_when_empty=args.until_empty or args.watch)
    print("stopped: %(done)d done, %(failed)d failed, %(lost)d lost" % worker.counts, flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
