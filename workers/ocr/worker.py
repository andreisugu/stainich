#!/usr/bin/env python3
"""Stainich OCR worker (Immich's "ocr" task, offloaded).

Claims `ocr` jobs, pulls a preview through the existing job-image endpoint, runs
RapidOCR (ONNX, CPU, ~15 MB of models) and posts the recognized lines back. The
server folds the text into its search index, so text inside photos becomes
findable with metadata search.

Config (env or --flags):
  STAINICH_URL       server base URL        (default http://stainich.example:2283)
  STAINICH_KEY       scoped worker API key  (or STAINICH_KEY_FILE)
  WORKER_ID         stable worker name     (default hostname-pid)
  BATCH             jobs per claim         (default 2)
  THUMB_SIZE        preview | thumbnail    (default preview)
  POLL              idle sleep seconds     (default 5)
  LEASE             lease seconds          (default 180)
  MIN_SCORE         OCR confidence cutoff  (default 0.5)
"""

import argparse
import http.client
import json
import os
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.parse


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
    if os.getenv("STAINICH_OCR_BOOTSTRAPPED"):
        raise SystemExit("rapidocr-onnxruntime missing even after bootstrap")
    # log() is defined further down; this runs before it exists.
    print("[ocr-worker] installing rapidocr-onnxruntime", file=sys.stderr, flush=True)
    subprocess.check_call([sys.executable, "-m", "pip", "install", "-q",
                           "rapidocr-onnxruntime"])
    os.environ["STAINICH_OCR_BOOTSTRAPPED"] = "1"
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


# A pooled socket can die without telling us: the server's keep-alive timeout
# fires, a NAT entry expires, a VPN drops the flow. Those failures all surface
# while sending or reading the *response status line*, never after a complete
# response, so replaying the request once on a fresh socket is safe here.
_RECONNECT_ON = (
    http.client.RemoteDisconnected,
    http.client.BadStatusLine,
    http.client.CannotSendRequest,
    http.client.ResponseNotReady,
    BrokenPipeError,
    ConnectionResetError,
    ConnectionAbortedError,
)


class KeepAliveClient:
    """One persistent HTTP/1.1 connection per calling thread to the Stainich API.

    urllib.request dials a new TCP connection (and, for https, a new TLS
    handshake) for every call, and this worker makes three per job -- image
    bytes, result, and the failure report -- plus one per idle poll. Over a VPN
    that handshake costs more than the job, and the API keeps the connection
    alive anyway.

    One socket per thread, not per process: the claim loop and the heartbeat
    thread must never take turns on the same connection. Reconnection is handled
    by retrying once on a dead pooled socket; a *fresh* socket that fails is a
    real network failure and propagates.

    Duplicated in the three workers on purpose: `colab run .../worker.py` copies
    a single file to the VM, so a shared module would not be there.
    """

    def __init__(self, base, key):
        parts = urllib.parse.urlsplit(base)
        if parts.scheme not in ("http", "https"):
            raise ValueError(f"unsupported URL scheme in {base!r}: need http:// or https://")
        self.scheme = parts.scheme
        self.host = parts.hostname or "localhost"
        self.port = parts.port  # None keeps the scheme default (80/443)
        self.prefix = parts.path.rstrip("/")
        self.key = key
        self._local = threading.local()

    def _open(self, timeout):
        factory = (http.client.HTTPSConnection if self.scheme == "https"
                   else http.client.HTTPConnection)
        # HTTPSConnection verifies certificates by default, as urlopen did.
        return factory(self.host, self.port, timeout=timeout)

    def _connection(self, timeout):
        """This thread's connection, carrying this call's deadline."""
        conn = getattr(self._local, "conn", None)
        if conn is None:
            conn = self._open(timeout)
            self._local.conn = conn
            return conn
        # Same socket, per-call deadline: an idle claim poll must not wait as long
        # as an image download.
        conn.timeout = timeout
        if conn.sock is not None:
            try:
                conn.sock.settimeout(timeout)
            except OSError:
                self.close()
                conn = self._open(timeout)
                self._local.conn = conn
        return conn

    def close(self):
        conn = getattr(self._local, "conn", None)
        self._local.conn = None
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass

    def _send(self, method, path, data, headers, timeout):
        conn = self._connection(timeout)
        try:
            conn.request(method, self.prefix + path, body=data, headers=headers)
            resp = conn.getresponse()
            raw = resp.read()
            status, will_close = resp.status, resp.will_close
        except BaseException:
            # A socket that raised mid-request is unusable: drop it so the next
            # call dials afresh instead of inheriting the broken state.
            self.close()
            raise
        if will_close:
            self.close()
        return status, raw

    def call(self, method, path, body=None, timeout=60):
        """(status, body bytes) for one request, reconnecting once if needed."""
        data = None
        headers = {"x-api-key": self.key, "Connection": "keep-alive"}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        reused = getattr(self._local, "conn", None) is not None
        try:
            return self._send(method, path, data, headers, timeout)
        except _RECONNECT_ON as e:
            if not reused:
                raise
            log(f"pooled connection to {self.host} died ({e}); reconnecting")
            self.close()
            return self._send(method, path, data, headers, timeout)

    def json(self, method, path, body=None, timeout=60):
        status, raw = self.call(method, path, body, timeout)
        self._check(status, path, raw)
        return json.loads(raw) if raw else {}

    def bytes(self, path, timeout=60):
        status, raw = self.call("GET", path, None, timeout)
        self._check(status, path, raw)
        return raw

    @staticmethod
    def _check(status, path, raw):
        if status >= 400:
            raise HTTPStatusError(status, path, raw.decode("utf-8", "replace"))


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
    ap.add_argument("--url", default=os.getenv("STAINICH_URL")
                                     or os.getenv("PICLITE_URL") or "http://stainich.example:2283")
    ap.add_argument("--key-file", default=os.getenv("STAINICH_KEY_FILE") or os.getenv("PICLITE_KEY_FILE") or "")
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

    key = os.getenv("STAINICH_KEY") or os.getenv("PICLITE_KEY") or ""
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set STAINICH_KEY or STAINICH_KEY_FILE")
        return 2

    engine = Engine(args.min_score)
    client = KeepAliveClient(args.url, key)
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
                client.json("POST", "/api/jobs/heartbeat",
                            {"workerId": args.worker_id, "leaseSeconds": args.lease})
            except Exception as e:
                log(f"heartbeat failed: {e}")

    threading.Thread(target=heartbeat, daemon=True).start()

    def report_failure(job_id, claim_token, message):
        try:
            client.json("POST", f"/api/jobs/{job_id}/fail",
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
            claimed = client.json(
                "POST", "/api/jobs/claim",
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
                img = client.bytes(f"/api/jobs/{jid}/image?size={args.size}")
                lines = engine.lines(img)
                text = " ".join(line["text"] for line in lines)
                result = json.dumps({"text": text, "lines": lines})
                client.json("POST", f"/api/jobs/{jid}/result",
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
