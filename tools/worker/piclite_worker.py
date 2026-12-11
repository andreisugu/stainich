#!/usr/bin/env python3
"""PicLite offloaded worker: OCR and CLIP jobs on a machine that is not the server.

The server owns the library and the search index but refuses to run models: it
lives under a 192M memory cap. This script drains the job queue from anywhere
that has network access to the server, does the model work, and posts the
results back. Nothing here talks to storage; the server hands out previews.

    # backfill: queue every image that has no OCR result yet, then drain it
    piclite_worker.py --base http://100.64.0.10:2283 --key-file ~/piclite.key \\
        --types ocr --backfill ocr --concurrency 6 --until-empty

Types implemented here: ocr, clip, clip-text. Face detection lives elsewhere;
claiming "face" from this script is refused rather than failed silently.

image embeddings (clip) and query embeddings (clip-text) must come from the
same model, otherwise the vectors are not comparable and smart search ranks
noise. Keep --clip-model/--clip-pretrained identical on both sides.
"""

from __future__ import annotations

import argparse
import json
import os
import signal
import sys
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor

STOP = threading.Event()


# --------------------------------------------------------------------------
# HTTP
# --------------------------------------------------------------------------


class Client:
    def __init__(self, base: str, key: str, timeout: float = 300.0) -> None:
        self.base = base.rstrip("/")
        self.key = key
        self.timeout = timeout

    def _request(self, path: str, payload=None, method: str | None = None):
        url = self.base + path
        data = None
        headers = {"x-api-key": self.key, "accept": "application/json"}
        if payload is not None:
            data = json.dumps(payload).encode()
            headers["content-type"] = "application/json"
        req = urllib.request.Request(url, data=data, headers=headers,
                                     method=method or ("POST" if data else "GET"))
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            body = resp.read()
        return json.loads(body) if body else {}

    def get(self, path: str):
        return self._request(path)

    def post(self, path: str, payload):
        return self._request(path, payload)

    def image(self, path: str) -> bytes:
        req = urllib.request.Request(self.base + path, headers={"x-api-key": self.key})
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            return resp.read()


# --------------------------------------------------------------------------
# OCR
# --------------------------------------------------------------------------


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
        self.engine = RapidOCR()
        self.min_confidence = min_confidence

    def run(self, image_bytes: bytes) -> str:
        from io import BytesIO

        from PIL import Image

        with Image.open(BytesIO(image_bytes)) as img:
            width, height = img.size
        result, _ = self.engine(image_bytes)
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
        self.lock = threading.Lock()
        self.model_name = model_name
        self.pretrained = pretrained

    def _encode(self, tensor):
        torch = self.torch
        with self.lock, torch.no_grad():
            features = self.model.encode_image(tensor)
            features = features / features.norm(dim=-1, keepdim=True)
        return features[0].tolist()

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
        with self.lock, torch.no_grad():
            features = self.model.encode_text(tokens)
            features = features / features.norm(dim=-1, keepdim=True)
        return json.dumps({"embedding": features[0].tolist(),
                           "model": self.model_name, "pretrained": self.pretrained})


# --------------------------------------------------------------------------
# Job loop
# --------------------------------------------------------------------------


class Worker:
    def __init__(self, client: Client, args) -> None:
        self.client = client
        self.args = args
        self.worker_id = args.worker_id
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
            raise

    def _result_for(self, job_type: str, job: dict) -> str:
        if job_type == "ocr":
            image = self.client.image("/api/jobs/%s/image?size=preview" % job["id"])
            return self.ocr.run(image)
        if job_type == "clip":
            image = self.client.image("/api/jobs/%s/image?size=preview" % job["id"])
            return self.clip.image(image)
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
    parser.add_argument("--base", default=os.environ.get("PICLITE_BASE", "http://localhost:2283"))
    parser.add_argument("--key-file", default=os.environ.get("PICLITE_KEY_FILE"))
    parser.add_argument("--key", default=os.environ.get("PICLITE_API_KEY"))
    parser.add_argument("--worker-id", default=os.environ.get("PICLITE_WORKER_ID", "piclite-worker"))
    parser.add_argument("--types", default="ocr",
                        help="comma separated: ocr, clip, clip-text")
    parser.add_argument("--backfill", metavar="TYPE",
                        help="queue every asset missing a TYPE result before draining")
    parser.add_argument("--backfill-limit", type=int, default=500)
    parser.add_argument("--batch", type=int, default=8)
    parser.add_argument("--concurrency", type=int, default=4)
    parser.add_argument("--lease", type=int, default=300)
    parser.add_argument("--until-empty", action="store_true")
    parser.add_argument("--min-confidence", type=float, default=0.3)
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
        parser.error("--key, --key-file or PICLITE_API_KEY is required")

    signal.signal(signal.SIGINT, lambda *_: STOP.set())
    signal.signal(signal.SIGTERM, lambda *_: STOP.set())

    worker = Worker(Client(args.base, key), args)
    if args.backfill:
        # Queueing the whole queue at once would put 200k rows in the jobs table
        # before the first result lands; interleaving keeps progress visible.
        while not STOP.is_set():
            queued, remaining = worker.backfill(args.backfill)
            worker.drain(stop_when_empty=True)
            if remaining <= 0:
                break
    else:
        worker.drain(stop_when_empty=args.until_empty)
    print("stopped: %(done)d done, %(failed)d failed, %(lost)d lost" % worker.counts, flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
