#!/usr/bin/env python3
"""PicLite offloaded face-detection worker.

Tiny by design: OpenCV (CPU) + the 228 KB YuNet ONNX model. It leases jobs from
PicLite, pulls a small image through the existing thumbnail endpoint, and posts
back normalized face boxes. No model weights are stored on the server, no GPU
runtime, no always-on service on the VM.

Config (env or --flags):
  PICLITE_URL        server base URL          (default http://piclite.example:2283)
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
import subprocess
import sys
import time
import urllib.error
import urllib.request

# YuNet is the OpenCV-zoo detector (small CNN, made for cv2.dnn); ArcFace needs
# onnxruntime because its export does not survive OpenCV's ONNX importer.
YUNET_URL = ("https://github.com/opencv/opencv_zoo/raw/main/models/"
             "face_detection_yunet/face_detection_yunet_2023mar.onnx")


def _ensure_runtime():
    """Self-bootstrap so `colab run .../face/worker.py` works on a fresh VM."""
    try:
        import cv2  # noqa: F401
        import numpy  # noqa: F401
        # Embed mode needs the ONNX runtime and a Colab image already ships cv2 and
        # numpy, so checking only those two skipped the install and died later with
        # "No module named 'onnxruntime'".
        import onnxruntime  # noqa: F401
        return
    except ImportError:
        pass
    if os.getenv("PICLITE_FACE_BOOTSTRAPPED"):
        raise SystemExit("opencv/numpy missing even after bootstrap")
    # log() is defined further down; this runs before it exists.
    print("[face-worker] installing numpy + opencv-python-headless + onnxruntime",
          file=sys.stderr, flush=True)
    subprocess.check_call([sys.executable, "-m", "pip", "install", "-q",
                           "numpy", "opencv-python-headless", "onnxruntime"])
    os.environ["PICLITE_FACE_BOOTSTRAPPED"] = "1"
    os.execv(sys.executable, [sys.executable, os.path.abspath(__file__), *sys.argv[1:]])


_ensure_runtime()

import cv2


def log(msg):
    print(f"[face-worker {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


def _fetch(url, dest):
    """Download a model once (used on Colab, where nothing is pre-staged)."""
    if not url or (os.path.isfile(dest) and os.path.getsize(dest) > 0):
        return dest
    log(f"downloading {url} -> {dest}")
    os.makedirs(os.path.dirname(dest) or ".", exist_ok=True)
    with urllib.request.urlopen(url, timeout=600) as resp, open(dest, "wb") as out:
        while True:
            chunk = resp.read(1 << 20)
            if not chunk:
                break
            out.write(chunk)
    return dest


class HTTPStatusError(RuntimeError):
    def __init__(self, code, path, body):
        super().__init__(f"HTTP {code} on {path}: {body[:200]!r}")
        self.code = code
        self.body = body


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
        raise HTTPStatusError(e.code, path, e.read().decode("utf-8", "replace")) from e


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
            landmarks = []
            for i in range(5):
                # YuNet landmarks are ABSOLUTE canvas coordinates in this OpenCV
                # build, not offsets from the box origin: verified on a real photo
                # where the box spanned normalized x 0.717-0.823 and its five
                # landmarks were 0.757-0.803 raw, but 1.474-1.520 once the box
                # origin was (wrongly) added. The old maths pushed every landmark
                # past 1.0, so they clamped to the image edge, alignment failed and
                # the ArcFace embeddings were either skipped or computed from a
                # bogus crop.
                lx = (float(f[4 + i * 2]) - xoff) / nw
                ly = (float(f[5 + i * 2]) - yoff) / nh
                landmarks.append([round(min(max(lx, 0.0), 1.0), 6), round(min(max(ly, 0.0), 1.0), 6)])
            out.append(
                {
                    "x1": round(min(max(nx1, 0.0), 1.0), 6),
                    "y1": round(min(max(ny1, 0.0), 1.0), 6),
                    "x2": round(min(max(nx2, 0.0), 1.0), 6),
                    "y2": round(min(max(ny2, 0.0), 1.0), 6),
                    "score": round(score, 4),
                    "landmarks": landmarks,
                }
            )
        return out


# ArcFace 5-point template (112x112), the standard insightface norm_crop target.
ARCFACE_TEMPLATE = None


class Embedder:
    """Turns detected faces into 512-d ArcFace embeddings.

    Detection runs on the small preview; the embed job re-reads the same preview
    plus the stored boxes and landmarks, aligns each face to the 112x112 ArcFace
    template and runs the ONNX model on CPU. Weights stay on the worker.
    """

    def __init__(self, model_path, input_size=112):
        global ARCFACE_TEMPLATE
        if not os.path.isfile(model_path):
            raise RuntimeError(
                f"embedding model not found: {model_path} (download an ArcFace 512-d ONNX, e.g. w600k_r50)"
            )
        import numpy as np

        self.np = np
        self.size = int(input_size)
        ARCFACE_TEMPLATE = np.array(
            [
                [38.2946, 51.6963],
                [73.5318, 51.5014],
                [56.0252, 71.7366],
                [41.5493, 92.3655],
                [70.7299, 92.2041],
            ],
            dtype=np.float32,
        )
        import onnxruntime as ort

        available = ort.get_available_providers()
        self.providers = [p for p in ("CUDAExecutionProvider", "CPUExecutionProvider")
                          if p in available]
        self.sess = ort.InferenceSession(model_path, providers=self.providers)
        self.input_name = self.sess.get_inputs()[0].name

    def align(self, img, landmarks):
        np = self.np
        h, w = img.shape[:2]
        pts = np.array([[float(x) * w, float(y) * h] for x, y in landmarks], dtype=np.float32)
        matrix, _ = cv2.estimateAffinePartial2D(pts, ARCFACE_TEMPLATE, method=cv2.LMEDS)
        if matrix is None:
            return None
        return cv2.warpAffine(img, matrix, (self.size, self.size), borderValue=0.0)

    def embedding(self, img, face):
        np = self.np
        landmarks = face.get("landmarks") or []
        if len(landmarks) != 5:
            return None
        aligned = self.align(img, landmarks)
        if aligned is None:
            return None
        blob = cv2.dnn.blobFromImage(
            aligned, 1.0 / 127.5, (self.size, self.size), (127.5, 127.5, 127.5), swapRB=True
        )
        out = self.sess.run(None, {self.input_name: blob.astype("float32")})[0]
        vec = np.asarray(out, dtype="float32").ravel()
        if vec.size == 0:
            return None
        norm = float(np.linalg.norm(vec))
        if norm > 0:
            vec = vec / norm
        return [round(float(v), 6) for v in vec]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("PICLITE_URL", "http://piclite.example:2283"))
    ap.add_argument("--key-file", default=os.getenv("PICLITE_KEY_FILE", ""))
    default_id = os.getenv("WORKER_ID") or f"{socket.gethostname()}-{os.getpid()}"
    ap.add_argument("--worker-id", default=default_id)
    ap.add_argument("--batch", type=int, default=int(os.getenv("BATCH", "4")))
    ap.add_argument("--size", default=os.getenv("THUMB_SIZE", "preview"))
    ap.add_argument("--input-size", type=int, default=int(os.getenv("INPUT_SIZE", "640")))
    ap.add_argument("--min-score", type=float, default=float(os.getenv("MIN_SCORE", "0.6")))
    ap.add_argument("--nms", type=float, default=float(os.getenv("NMS", "0.3")))
    ap.add_argument("--poll", type=int, default=int(os.getenv("POLL", "10")))
    ap.add_argument("--lease", type=int, default=int(os.getenv("LEASE", "180")),
                    help="lease seconds; heartbeat renews at a third of this")
    ap.add_argument("--model", default=os.getenv("MODEL", os.path.join(os.path.dirname(__file__), "yunet.onnx")))
    ap.add_argument("--mode", choices=("detect", "embed"), default=os.getenv("MODE", "detect"),
                    help="detect: face boxes; embed: 512-d embeddings for detected faces")
    ap.add_argument("--embed-model", default=os.getenv("EMBED_MODEL", os.path.join(os.path.dirname(__file__), "arcface.onnx")),
                    help="ArcFace 512-d ONNX model for --mode embed")
    ap.add_argument("--model-url", default=os.getenv("MODEL_URL", YUNET_URL),
                    help="where to fetch the detector when --model is missing (Colab)")
    ap.add_argument("--embed-model-url", default=os.getenv("EMBED_MODEL_URL", ""),
                    help="where to fetch the ArcFace model when --embed-model is missing; "
                         "unset by default because those weights are not redistributable")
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

    if args.mode == "embed":
        args.embed_model = _fetch(args.embed_model_url, args.embed_model)
        embedder = Embedder(args.embed_model)
        job_type = "face-embed"
        log(f"ready embed (worker={args.worker_id}, batch={args.batch}, model={os.path.basename(args.embed_model)})")
    else:
        args.model = _fetch(args.model_url, args.model)
        detector = Detector(args.model, args.min_score, args.nms, args.input_size)
        job_type = "face"
        log(f"ready detect (worker={args.worker_id}, batch={args.batch}, size={args.size}, input={args.input_size}, model={os.path.basename(args.model)})")

    running = True

    def stop(_signum, _frame):
        nonlocal running
        running = False

    import signal

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    # Heartbeat keeps this worker's leases alive. If it cannot reach the server,
    # leases expire and another worker may take over; we then conform when our
    # result is rejected with 409 rather than fighting over the job.
    import threading

    stop_heartbeat = threading.Event()

    def heartbeat():
        interval = max(15, args.lease // 3)
        while not stop_heartbeat.wait(interval):
            try:
                http_json(args.url, key, "POST", "/api/jobs/heartbeat",
                          {"workerId": args.worker_id, "leaseSeconds": args.lease})
            except Exception as e:
                log(f"heartbeat failed: {e}")

    hb = threading.Thread(target=heartbeat, daemon=True)
    hb.start()

    def report_failure(jid, claim_token, message):
        """Return True when the job is still ours (retry later), False when the
        claim was lost and the new owner's outcome stands."""
        try:
            http_json(args.url, key, "POST", f"/api/jobs/{jid}/fail",
                      {"workerId": args.worker_id, "claimToken": claim_token, "error": message})
            return True
        except HTTPStatusError as e:
            if e.code == 409:
                log(f"claim lost on {jid}; conforming to the new owner")
                return False
            log(f"could not report failure: {e}")
            return False
        except Exception as e:
            log(f"could not report failure: {e}")
            return False

    total = 0
    idle_polls = 0
    failures = 0
    while running:
        try:
            claimed = http_json(
                args.url, key, "POST", "/api/jobs/claim",
                {"workerId": args.worker_id, "types": [job_type],
                 "limit": args.batch, "leaseSeconds": args.lease},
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
                payload = http_bytes(args.url, key, f"/api/jobs/{jid}/image?size={args.size}")
                if args.mode == "embed":
                    faces = http_json(args.url, key, "GET", f"/api/jobs/{jid}/faces").get("faces", [])
                    if not faces:
                        http_json(
                            args.url, key, "POST", f"/api/jobs/{jid}/result",
                            {"workerId": args.worker_id, "claimToken": claim_token, "result": "[]"},
                        )
                        total += 1
                        log(f"done {asset_id}: no faces to embed")
                        continue
                    arr = embedder.np.frombuffer(payload, dtype=embedder.np.uint8)
                    img = cv2.imdecode(arr, cv2.IMREAD_COLOR)
                    if img is None:
                        raise RuntimeError("could not decode image")
                    results = []
                    for face in faces:
                        vec = embedder.embedding(img, face)
                        if vec is None:
                            continue
                        if len(vec) != 512:
                            log(f"model returned {len(vec)}-d embedding; the server expects 512 (ArcFace w600k_r50)")
                            break
                        results.append({"faceId": face["faceId"], "embedding": vec})
                    result_json = json.dumps(results)
                    done_msg = f"{len(results)} embedding(s)"
                else:
                    boxes = detector.boxes(payload)
                    result_json = json.dumps(boxes)
                    done_msg = f"{len(boxes)} face(s)"
                http_json(
                    args.url, key, "POST", f"/api/jobs/{jid}/result",
                    {"workerId": args.worker_id, "claimToken": claim_token,
                     "result": result_json},
                )
                total += 1
                log(f"done {asset_id}: {done_msg}")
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
