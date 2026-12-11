#!/usr/bin/env python3
"""PicLite OCR worker (Immich's "ocr" task, offloaded).

Claims `ocr` jobs, pulls a preview through the existing job-image endpoint, runs
RapidOCR (ONNX, CPU, ~15 MB of models) and posts the recognized lines back. The
server folds the text into its search index, so text inside photos becomes
findable with metadata search.

Config (env or --flags):
  PICLITE_URL       server base URL        (default http://piclite.example:2283)
  PICLITE_KEY       scoped worker API key  (or PICLITE_KEY_FILE)
  WORKER_ID         stable worker name     (default hostname-pid)
  BATCH             jobs per claim         (default 2)
  THUMB_SIZE        preview | thumbnail    (default preview)
  POLL              idle sleep seconds     (default 5)
  LEASE             lease seconds          (default 180)
  MIN_SCORE         OCR confidence cutoff  (default 0.5)
"""

import argparse
import json
import os
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request


def _ensure_runtime():
    """Self-bootstrap so `colab run .../ocr/worker.py` works on a fresh VM.

    rapidocr-onnxruntime ships its own ~15 MB models, so there is nothing to stage
    beyond the package itself.
    """
    try:
        import rapidocr_onnxruntime  # noqa: F401
        return
    except ImportError:
        pass
    if os.getenv("PICLITE_OCR_BOOTSTRAPPED"):
        raise SystemExit("rapidocr-onnxruntime missing even after bootstrap")
    # log() is defined further down; this runs before it exists.
    print("[ocr-worker] installing rapidocr-onnxruntime", file=sys.stderr, flush=True)
    subprocess.check_call([sys.executable, "-m", "pip", "install", "-q",
                           "rapidocr-onnxruntime"])
    os.environ["PICLITE_OCR_BOOTSTRAPPED"] = "1"
    os.execv(sys.executable, [sys.executable, os.path.abspath(__file__), *sys.argv[1:]])


_ensure_runtime()

from rapidocr_onnxruntime import RapidOCR


def log(msg):
    print(f"[ocr-worker {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


class HTTPStatusError(RuntimeError):
    def __init__(self, code, path, body):
        super().__init__(f"HTTP {code} on {path}: {body[:200]!r}")
        self.code = code
        self.body = body


def http_json(base, key, method, path, body=None, timeout=60):
    url = base.rstrip("/") + path
    data = None
    headers = {"x-api-key": key}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
        return json.loads(raw) if raw else {}
    except urllib.error.HTTPError as e:
        raise HTTPStatusError(e.code, path, e.read().decode("utf-8", "replace")) from e


def http_bytes(base, key, path, timeout=60):
    req = urllib.request.Request(base.rstrip("/") + path, headers={"x-api-key": key})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.read()


class Engine:
    """RapidOCR wrapper. Boxes come back in pixels; the server stores fractions."""

    def __init__(self, min_score):
        self.min_score = float(min_score)
        self.ocr = RapidOCR()

    def lines(self, image_bytes):
        result, _ = self.ocr(image_bytes)
        if not result:
            return []
        from PIL import Image  # rapidocr already depends on Pillow

        import io

        with Image.open(io.BytesIO(image_bytes)) as im:
            width, height = im.size
        if width <= 0 or height <= 0:
            return []
        out = []
        for item in result:
            box, text, score = item[0], item[1], float(item[2])
            if score < self.min_score or not text.strip():
                continue
            xs = [float(p[0]) for p in box]
            ys = [float(p[1]) for p in box]
            out.append(
                {
                    "text": text.strip(),
                    "x1": round(min(max(min(xs) / width, 0.0), 1.0), 6),
                    "y1": round(min(max(min(ys) / height, 0.0), 1.0), 6),
                    "x2": round(min(max(max(xs) / width, 0.0), 1.0), 6),
                    "y2": round(min(max(max(ys) / height, 0.0), 1.0), 6),
                    "confidence": round(score, 4),
                }
            )
        return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("PICLITE_URL", "http://piclite.example:2283"))
    ap.add_argument("--key-file", default=os.getenv("PICLITE_KEY_FILE", ""))
    default_id = os.getenv("WORKER_ID") or f"{socket.gethostname()}-{os.getpid()}"
    ap.add_argument("--worker-id", default=default_id)
    ap.add_argument("--batch", type=int, default=int(os.getenv("BATCH", "2")))
    ap.add_argument("--size", default=os.getenv("THUMB_SIZE", "preview"))
    ap.add_argument("--poll", type=int, default=int(os.getenv("POLL", "5")))
    ap.add_argument("--lease", type=int, default=int(os.getenv("LEASE", "180")))
    ap.add_argument("--min-score", type=float, default=float(os.getenv("MIN_SCORE", "0.5")))
    ap.add_argument("--once", action="store_true", help="process one batch then exit")
    ap.add_argument("--drain", action="store_true",
                    help="exit once the queue stays empty (for on-demand/Colab sessions)")
    args = ap.parse_args()

    key = os.getenv("PICLITE_KEY", "")
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set PICLITE_KEY or PICLITE_KEY_FILE")
        return 2

    engine = Engine(args.min_score)
    log(f"ready (worker={args.worker_id}, batch={args.batch}, size={args.size})")

    running = True

    def stop(_signum, _frame):
        nonlocal running
        running = False

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    stop_heartbeat = threading.Event()

    def heartbeat():
        interval = max(15, args.lease // 3)
        while not stop_heartbeat.wait(interval):
            try:
                http_json(args.url, key, "POST", "/api/jobs/heartbeat",
                          {"workerId": args.worker_id, "leaseSeconds": args.lease})
            except Exception as e:
                log(f"heartbeat failed: {e}")

    threading.Thread(target=heartbeat, daemon=True).start()

    def report_failure(job_id, claim_token, message):
        try:
            http_json(args.url, key, "POST", f"/api/jobs/{job_id}/fail",
                      {"workerId": args.worker_id, "claimToken": claim_token, "error": message})
            return True
        except HTTPStatusError as e:
            if e.code == 409:
                log(f"claim lost on {job_id}; conforming to the new owner")
            else:
                log(f"could not report failure: {e}")
            return False
        except Exception as e:
            log(f"could not report failure: {e}")
            return False

    total = 0
    idle_polls = 0
    while running:
        try:
            claimed = http_json(
                args.url, key, "POST", "/api/jobs/claim",
                {"workerId": args.worker_id, "types": ["ocr"], "limit": args.batch,
                 "leaseSeconds": args.lease},
            ).get("jobs", [])
        except Exception as e:
            log(f"claim failed: {e}")
            if args.once:
                return 1
            time.sleep(min(args.poll, 15))
            continue

        if not claimed:
            idle_polls += 1
            if args.drain and idle_polls >= 2:
                log("queue drained; exiting on-demand session")
                break
            if args.once:
                return 0
            time.sleep(args.poll)
            continue

        idle_polls = 0
        for job in claimed:
            if not running:
                break
            jid = job.get("id", "")
            asset_id = job.get("assetId", "")
            claim_token = job.get("claimToken", "")
            try:
                img = http_bytes(args.url, key, f"/api/jobs/{jid}/image?size={args.size}")
                lines = engine.lines(img)
                text = " ".join(line["text"] for line in lines)
                result = json.dumps({"text": text, "lines": lines})
                http_json(args.url, key, "POST", f"/api/jobs/{jid}/result",
                          {"workerId": args.worker_id, "claimToken": claim_token,
                           "result": result})
                total += 1
                log(f"done {asset_id}: {len(lines)} line(s), {len(text)} chars")
            except HTTPStatusError as e:
                if e.code == 409:
                    log(f"claim lost on {asset_id}; conforming to the new owner")
                    continue
                log(f"failed {asset_id}: {e}")
                report_failure(jid, claim_token, str(e)[:300])
            except Exception as e:
                log(f"failed {asset_id}: {e}")
                report_failure(jid, claim_token, str(e)[:300])

        if args.once:
            return 0

    stop_heartbeat.set()
    log(f"stopped ({total} assets processed)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
