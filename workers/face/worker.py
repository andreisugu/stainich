#!/usr/bin/env python3
"""PicLite offloaded face-detection worker.

Tiny by design: OpenCV (CPU) + the 228 KB YuNet ONNX model. It leases jobs from
PicLite, pulls a small image through the existing thumbnail endpoint, and posts
back normalized face boxes. No model weights are stored on the server, no GPU
runtime, no always-on service on the VM.

Config (env or --flags):
  PICLITE_URL        server base URL          (default http://100.64.0.10:2283)
  PICLITE_KEY        scoped worker API key    (required, or PICLITE_KEY_FILE)
  PICLITE_KEY_FILE   read the key from a file (chmod 600 recommended)
  WORKER_ID          stable worker name       (default: hostname)
  BATCH              jobs per claim           (default 4, max 20)
  THUMB_SIZE         preview | thumbnail      (default preview)
  MIN_SCORE          YuNet confidence cutoff (default 0.6)
  NMS                YuNet NMS threshold     (default 0.3)
  POLL               idle sleep seconds      (default 10)
  MODEL              path to yunet.onnx       (default: beside this script)
"""

import argparse
import json
import os
import socket
import sys
import time
import urllib.error
import urllib.request

import cv2


def log(msg):
    print(f"[face-worker {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


def http_json(base, key, method, path, body=None, timeout=30):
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
        raise RuntimeError(f"HTTP {e.code} on {path}: {e.read()[:200]!r}") from e


def http_bytes(base, key, path, timeout=30):
    req = urllib.request.Request(base.rstrip("/") + path, headers={"x-api-key": key})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.read()


class Detector:
    def __init__(self, model_path, min_score, nms, input_size=640):
        if not os.path.isfile(model_path):
            raise RuntimeError(f"YuNet model not found: {model_path}")
        import numpy as np

        self.np = np
        self.size = int(input_size)
        # Fixed input size is important: OpenCV's graph engine reallocates its
        # inference buffers whenever setInputSize changes. With a different
        # image size per photo that grows to >500 MB over a few hundred jobs.
        # Letterboxing every image to one canvas allocates once and stays flat.
        self.det = cv2.FaceDetectorYN.create(
            model_path, "", (self.size, self.size), float(min_score), float(nms), 5000
        )

    def boxes(self, jpeg_bytes):
        np = self.np
        arr = np.frombuffer(jpeg_bytes, dtype=np.uint8)
        img = cv2.imdecode(arr, cv2.IMREAD_COLOR)
        if img is None:
            raise RuntimeError("could not decode image")
        h, w = img.shape[:2]
        scale = min(self.size / w, self.size / h)
        nw = max(1, int(round(w * scale)))
        nh = max(1, int(round(h * scale)))
        resized = cv2.resize(img, (nw, nh), interpolation=cv2.INTER_AREA)
        canvas = np.zeros((self.size, self.size, 3), dtype=np.uint8)
        xoff = (self.size - nw) // 2
        yoff = (self.size - nh) // 2
        canvas[yoff : yoff + nh, xoff : xoff + nw] = resized
        _, faces = self.det.detect(canvas)
        if faces is None:
            return []
        out = []
        for f in faces:
            score = float(f[14])
            if score < 0:
                continue
            # OpenCV 5.x FaceDetectorYN emits [x, y, width, height, ...] and
            # landmarks relative to the box origin (older docs say x1,y1,x2,y2;
            # empirically the graph engine uses xywh - verify before changing).
            x, y, bw, bh = (float(v) for v in f[:4])
            if bw <= 0 or bh <= 0:
                continue
            x1, y1, x2, y2 = x, y, x + bw, y + bh
            # Undo letterbox padding, then normalize to the original aspect.
            nx1 = (x1 - xoff) / nw
            ny1 = (y1 - yoff) / nh
            nx2 = (x2 - xoff) / nw
            ny2 = (y2 - yoff) / nh
            out.append(
                {
                    "x1": round(min(max(nx1, 0.0), 1.0), 6),
                    "y1": round(min(max(ny1, 0.0), 1.0), 6),
                    "x2": round(min(max(nx2, 0.0), 1.0), 6),
                    "y2": round(min(max(ny2, 0.0), 1.0), 6),
                    "score": round(score, 4),
                }
            )
        return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("PICLITE_URL", "http://100.64.0.10:2283"))
    ap.add_argument("--key-file", default=os.getenv("PICLITE_KEY_FILE", ""))
    ap.add_argument("--worker-id", default=os.getenv("WORKER_ID", socket.gethostname()))
    ap.add_argument("--batch", type=int, default=int(os.getenv("BATCH", "4")))
    ap.add_argument("--size", default=os.getenv("THUMB_SIZE", "preview"))
    ap.add_argument("--input-size", type=int, default=int(os.getenv("INPUT_SIZE", "640")))
    ap.add_argument("--min-score", type=float, default=float(os.getenv("MIN_SCORE", "0.6")))
    ap.add_argument("--nms", type=float, default=float(os.getenv("NMS", "0.3")))
    ap.add_argument("--poll", type=int, default=int(os.getenv("POLL", "10")))
    ap.add_argument("--model", default=os.getenv("MODEL", os.path.join(os.path.dirname(__file__), "yunet.onnx")))
    ap.add_argument("--once", action="store_true", help="process one batch then exit")
    args = ap.parse_args()

    key = os.getenv("PICLITE_KEY", "")
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set PICLITE_KEY or PICLITE_KEY_FILE")
        return 2

    detector = Detector(args.model, args.min_score, args.nms, args.input_size)
    log(f"ready (worker={args.worker_id}, batch={args.batch}, size={args.size}, input={args.input_size}, model={os.path.basename(args.model)})")

    running = True

    def stop(_signum, _frame):
        nonlocal running
        running = False

    import signal

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    total = 0
    failures = 0
    while running:
        try:
            claimed = http_json(
                args.url, key, "POST", "/api/jobs/claim",
                {"workerId": args.worker_id, "types": ["face"], "limit": args.batch},
            ).get("jobs", [])
            failures = 0
        except Exception as e:
            failures += 1
            log(f"claim failed: {e}")
            if args.once and failures >= 3:
                log("giving up after 3 failed claims")
                return 1
            time.sleep(min(args.poll, 15))
            continue

        if not claimed:
            if args.once:
                return 0
            time.sleep(args.poll)
            continue

        for job in claimed:
            if not running:
                break
            jid = job.get("id", "")
            asset_id = job.get("assetId", "")
            try:
                img = http_bytes(args.url, key, f"/api/jobs/{jid}/image?size={args.size}")
                boxes = detector.boxes(img)
                http_json(
                    args.url, key, "POST", f"/api/jobs/{jid}/result",
                    {"workerId": args.worker_id, "result": json.dumps(boxes)},
                )
                total += 1
                log(f"done {asset_id}: {len(boxes)} face(s)")
            except Exception as e:
                log(f"failed {asset_id}: {e}")
                try:
                    http_json(
                        args.url, key, "POST", f"/api/jobs/{jid}/fail",
                        {"workerId": args.worker_id, "error": str(e)[:300]},
                    )
                except Exception as inner:
                    log(f"could not report failure: {inner}")

        if args.once:
            return 0
    log(f"stopped ({total} assets processed)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
