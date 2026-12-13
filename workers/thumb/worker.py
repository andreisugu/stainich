#!/usr/bin/env python3
"""Stainich media-thumb worker (the renditions the server cannot make itself).

Stainich renders thumbnails for the formats it can decode. HEVC/VP9/AV1 videos
and HEIC/AVIF (or otherwise unsupported) stills need a real video/image decoder,
which does not belong on a 1 vCPU / ~400 MiB host, so those assets are queued as
`media-thumb` jobs and drained here: this machine downloads the original, renders
two JPEGs (`thumbnail` 250 px and `preview` 1440 px on the long edge) and uploads
them. The dependencies are the standard library plus `ffmpeg`; Pillow is used
when it is installed because it decodes stills faster and honours EXIF
orientation, and ffmpeg is the fallback for anything it cannot open.

Job contract (the same `/api/jobs/*` group the ML workers use):
  POST /api/jobs/claim                 {"workerId", "types": ["media-thumb"], ...}
  GET  /api/assets/{assetId}/original  the bytes, streamed to a temp file
  POST /api/jobs/{id}/thumbnail?size=thumbnail|preview&workerId=&claimToken=
                                       one raw JPEG body per rendition
  POST /api/jobs/{id}/result           {"workerId", "claimToken",
                                        "result": {"sizes": [...]}}
  POST /api/jobs/{id}/fail             {"workerId", "claimToken", "error": "..."}

Config (env or --flags): STAINICH_URL / STAINICH_KEY(_FILE) / WORKER_ID / LEASE.
"""

import argparse
import http.client
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse


def log(msg):
    print(f"[thumb-worker {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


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
    handshake) for every call, and this worker makes up to three per job -- job
    detail, image bytes, result -- plus one per idle poll. Over a VPN that
    handshake dominates a small job, and the API keeps the connection alive
    anyway.

    One socket per thread, not per process: the claim loop and the heartbeat
    thread must never take turns on the same connection. Reconnection is handled
    by retrying once on a dead pooled socket; a *fresh* socket that fails is a
    real network failure and propagates.

    Duplicated in the four workers on purpose: `colab run .../worker.py` copies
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


# The two renditions the API stores, long-edge bounded, in the order they are
# uploaded. Immich uses the same names; the edges are what a phone gallery and the
# detail view actually ask for.
THUMBNAIL_EDGE = 250
PREVIEW_EDGE = 1440
SIZES = (("thumbnail", THUMBNAIL_EDGE), ("preview", PREVIEW_EDGE))
JPEG_QUALITY = 82
FFMPEG_QUALITY = 3          # ffmpeg's -q:v scale for mjpeg: 2-5 is visually lossless
DEFAULT_MAX_BYTES = 512 * 1024 * 1024
RENDER_TIMEOUT = 600

# The payload's `type` wins; the extension is the fallback, because a still handed
# to ffmpeg still works, while a video handed to Pillow fails outright.
VIDEO_EXTENSIONS = frozenset((
    ".mp4", ".m4v", ".mov", ".avi", ".mkv", ".webm", ".wmv", ".flv", ".mpg",
    ".mpeg", ".mts", ".m2ts", ".ts", ".3gp", ".3g2", ".ogv", ".mxf", ".hevc",
    ".h265",
))

CLAIM_PATH = "/api/jobs/claim"
HEARTBEAT_PATH = "/api/jobs/heartbeat"


def _retry(client, send):
    """Run `send` on this thread's pooled socket, replaying once if it died.

    KeepAliveClient speaks whole bodies only (`call` returns `bytes`), and a
    512 MiB original must neither sit in RAM nor be truncated, so the two calls
    below drive the same pooled connection one layer beneath it. The retry rule is
    the client's own: replay once on a socket we did not just dial, and let a
    fresh socket's failure propagate.
    """
    reused = getattr(client._local, "conn", None) is not None
    try:
        return send()
    except _RECONNECT_ON as e:
        if not reused:
            raise
        log(f"pooled connection to {client.host} died ({e}); reconnecting")
        client.close()
        return send()


def download_original(client, path, sink, max_bytes, timeout=RENDER_TIMEOUT):
    """Stream `path` into the open binary file `sink`; return the byte count.

    Bounded by `max_bytes` so one hostile or simply huge original cannot fill the
    disk, and the sink is rewound inside the retry so a replay cannot append a
    second copy to the first.
    """
    def send():
        sink.seek(0)
        sink.truncate()
        return _stream_to_file(client, path, sink, max_bytes, timeout)

    return _retry(client, send)


def _stream_to_file(client, path, sink, max_bytes, timeout):
    conn = client._connection(timeout)
    headers = {"x-api-key": client.key, "Connection": "keep-alive"}
    try:
        conn.request("GET", client.prefix + path, headers=headers)
        resp = conn.getresponse()
        if resp.status >= 400:
            raw = resp.read(2048)
            raise HTTPStatusError(resp.status, path, raw.decode("utf-8", "replace"))
        if resp.length and resp.length > max_bytes:
            raise RuntimeError(f"{path} is {resp.length} bytes, over the "
                               f"--max-bytes limit of {max_bytes}")
        written = 0
        while True:
            chunk = resp.read(1 << 20)
            if not chunk:
                break
            written += len(chunk)
            if written > max_bytes:
                raise RuntimeError(f"{path} exceeded the --max-bytes limit of {max_bytes}")
            sink.write(chunk)
        if resp.will_close:
            client.close()
        return written
    except BaseException:
        # An unread body would be parsed as the next response: a socket that
        # raises (or that is abandoned over the size limit) cannot be reused.
        client.close()
        raise


def upload_jpeg(client, path, data, timeout=120):
    """POST raw JPEG bytes; the thumbnail endpoints take a body, not JSON."""
    def send():
        conn = client._connection(timeout)
        headers = {"x-api-key": client.key, "Connection": "keep-alive",
                   "Content-Type": "image/jpeg"}
        try:
            conn.request("POST", client.prefix + path, body=data, headers=headers)
            resp = conn.getresponse()
            raw = resp.read()
            status, will_close = resp.status, resp.will_close
        except BaseException:
            client.close()
            raise
        if will_close:
            client.close()
        if status >= 400:
            raise HTTPStatusError(status, path, raw.decode("utf-8", "replace"))
        return len(data)

    return _retry(client, send)


def thumbnail_path(job_id, size, worker_id, claim_token):
    """The rendition upload URL, with the claim it belongs to.

    The route takes a raw JPEG body rather than a JSON envelope, so the claim
    travels in the query string; the server stores nothing under a claim that has
    been reclaimed by another worker.
    """
    query = urllib.parse.urlencode({"size": size, "workerId": worker_id,
                                    "claimToken": claim_token})
    return f"/api/jobs/{urllib.parse.quote(str(job_id), safe='')}/thumbnail?{query}"


def job_kind(payload):
    """VIDEO or IMAGE for one job payload ({"type", "originalFileName"})."""
    payload = payload or {}
    declared = str(payload.get("type") or "").strip().upper()
    if declared in ("VIDEO", "IMAGE"):
        return declared
    ext = os.path.splitext(str(payload.get("originalFileName") or ""))[1].lower()
    return "VIDEO" if ext in VIDEO_EXTENSIONS else "IMAGE"


def scale_filter(edge):
    """ffmpeg filter: at most `edge` px on the long edge, aspect kept, no upscale."""
    return (f"scale='min(iw,{int(edge)})':'min(ih,{int(edge)})'"
            ":force_original_aspect_ratio=decrease")


def ffmpeg_binary(explicit=""):
    """The ffmpeg to run, or a message that says what to install."""
    binary = explicit or shutil.which("ffmpeg")
    if not binary:
        raise RuntimeError("ffmpeg is not installed (or not on PATH); "
                           "install it or pass --ffmpeg")
    return binary


def render_ffmpeg(src, out, edge, binary="", quality=FFMPEG_QUALITY, timeout=RENDER_TIMEOUT):
    """One JPEG frame -- the first for a video -- at most `edge` px long."""
    argv = [ffmpeg_binary(binary), "-hide_banner", "-loglevel", "error", "-y",
            "-i", str(src), "-frames:v", "1", "-vf", scale_filter(edge),
            "-q:v", str(int(quality)), str(out)]
    subprocess.run(argv, check=True, timeout=timeout, stdin=subprocess.DEVNULL)
    if not os.path.isfile(out) or os.path.getsize(out) == 0:
        raise RuntimeError(f"ffmpeg wrote no frame for {os.path.basename(str(src))}")
    return out


def pillow_modules():
    """PIL's Image/ImageOps, with HEIC/AVIF registered when pillow-heif is there."""
    from PIL import Image, ImageOps
    try:
        import pillow_heif
        pillow_heif.register_heif_opener()
    except Exception:
        # Optional. Without it a HEIC fails in Pillow and falls through to
        # ffmpeg, whose error names the codec instead of a bare ImportError.
        pass
    return Image, ImageOps


def render_pillow(src, out, edge, quality=JPEG_QUALITY):
    """One JPEG at most `edge` px long, EXIF orientation applied (no upscale)."""
    Image, ImageOps = pillow_modules()
    opened = Image.open(src)
    try:
        image = ImageOps.exif_transpose(opened) or opened
        image.thumbnail((int(edge), int(edge)), Image.LANCZOS)  # keeps the aspect ratio
        if image.mode not in ("RGB", "L"):
            image = image.convert("RGB")
        image.save(out, "JPEG", quality=int(quality), optimize=True)
    finally:
        opened.close()
    return out


def render_job(src, kind, out_dir, sizes=SIZES, quality=JPEG_QUALITY, binary="",
               timeout=RENDER_TIMEOUT):
    """{size: jpeg path} for one original; raises when nothing could be rendered.

    Stills go through Pillow first and fall back to ffmpeg for the formats it
    cannot open; videos are ffmpeg only, because Pillow has no video decoder. One
    size failing does not throw away the other: a partial set is still worth
    uploading, and the caller reports whichever sizes it got.
    """
    rendered, errors = {}, []
    for size, edge in sizes:
        out = os.path.join(out_dir, f"{size}.jpg")
        if kind == "IMAGE":
            try:
                rendered[size] = render_pillow(src, out, edge, quality)
                continue
            except Exception as e:  # noqa: BLE001 - every decoder failure falls back
                log(f"Pillow could not render {size} ({e}); trying ffmpeg")
                errors.append(f"pillow: {e}")
        try:
            rendered[size] = render_ffmpeg(src, out, edge, binary, timeout=timeout)
        except Exception as e:  # noqa: BLE001 - reported by the caller as a failure
            log(f"ffmpeg could not render {size} ({e})")
            errors.append(f"ffmpeg: {e}")
    if not rendered:
        raise RuntimeError("; ".join(dict.fromkeys(errors)) or "could not render")
    return rendered


def build_arg_parser():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("STAINICH_URL")
                                     or os.getenv("PICLITE_URL") or "http://stainich.example:2283")
    ap.add_argument("--key-file", default=os.getenv("STAINICH_KEY_FILE") or os.getenv("PICLITE_KEY_FILE") or "")
    default_id = os.getenv("WORKER_ID") or f"{socket.gethostname()}-{os.getpid()}"
    ap.add_argument("--worker-id", default=default_id)
    # A video decode plus a 512 MiB download is minutes, not seconds, so the lease
    # is longer than the ONNX workers' 180 s (the server clamps it to 900 s).
    ap.add_argument("--lease", type=int, default=int(os.getenv("LEASE", "600")))
    ap.add_argument("--poll-min", type=float, default=float(os.getenv("POLL_MIN", "1.0")),
                    help="idle sleep before the first backoff step (default 1 s)")
    ap.add_argument("--poll-max", type=float, default=float(os.getenv("POLL_MAX", "15.0")),
                    help="idle backoff ceiling in seconds (default 15 s)")
    ap.add_argument("--max-bytes", type=int,
                    default=int(os.getenv("MAX_BYTES", str(DEFAULT_MAX_BYTES))),
                    help="largest original this worker will download (default 512 MiB)")
    ap.add_argument("--tmp-dir", default=os.getenv("TMP_DIR", ""),
                    help="where originals are spooled (default: the system temp dir)")
    ap.add_argument("--ffmpeg", default=os.getenv("FFMPEG", ""),
                    help="ffmpeg binary (default: the one on PATH)")
    ap.add_argument("--quality", type=int, default=int(os.getenv("JPEG_QUALITY", str(JPEG_QUALITY))),
                    help=f"JPEG quality for both renditions (default {JPEG_QUALITY})")
    ap.add_argument("--once", action="store_true", help="process one batch then exit")
    ap.add_argument("--drain", action="store_true",
                    help="exit once the queue stays empty (for on-demand sessions)")
    return ap


def payload_of(job):
    """The job's payload as a dict; the server may send it as a JSON string."""
    payload = job.get("payload") or {}
    if isinstance(payload, str):
        try:
            payload = json.loads(payload)
        except ValueError:
            return {}
    return payload if isinstance(payload, dict) else {}


def main(argv=None):
    args = build_arg_parser().parse_args(argv)

    key = os.getenv("STAINICH_KEY") or os.getenv("PICLITE_KEY") or ""
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set STAINICH_KEY or STAINICH_KEY_FILE")
        return 2

    client = KeepAliveClient(args.url, key)
    log(f"ready (worker={args.worker_id}, lease={args.lease}s, "
        f"max-bytes={args.max_bytes}, ffmpeg={args.ffmpeg or 'PATH'})")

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
                client.json("POST", HEARTBEAT_PATH,
                            {"workerId": args.worker_id, "leaseSeconds": args.lease})
            except Exception as e:
                # A missed beat is not fatal: the lease is minutes long, so the
                # next beat is what actually has to arrive.
                log(f"heartbeat failed: {e}")

    threading.Thread(target=heartbeat, daemon=True).start()

    def report_failure(job_id, claim_token, message):
        try:
            client.json("POST", f"/api/jobs/{job_id}/fail",
                        {"workerId": args.worker_id, "claimToken": claim_token,
                         "error": message})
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

    delay = max(0.05, float(args.poll_min))
    ceiling = max(delay, float(args.poll_max))
    total = 0
    idle_polls = 0
    while running:
        try:
            claimed = client.json(
                "POST", CLAIM_PATH,
                {"workerId": args.worker_id, "types": ["media-thumb"],
                 "limit": 1, "leaseSeconds": args.lease},
            ).get("jobs", [])
        except Exception as e:
            log(f"claim failed: {e}")
            if args.once:
                return 1
            time.sleep(1.0)
            continue

        if not claimed:
            idle_polls += 1
            if args.drain and idle_polls >= 2:
                log("queue drained; exiting on-demand session")
                break
            if args.once:
                return 0
            time.sleep(delay)
            # An idle claim is a SQLite write on a 1 vCPU server, and a thumb job
            # has no deadline: back off x1.5 to a 15 s ceiling and snap back on the
            # first claim, which turns 60 writes a minute into 4.
            delay = min(ceiling, delay * 1.5)
            continue

        idle_polls = 0
        delay = max(0.05, float(args.poll_min))
        for job in claimed:
            if not running:
                break
            jid = job.get("id", "")
            asset_id = job.get("assetId", "")
            claim_token = job.get("claimToken", "")
            payload = payload_of(job)
            # One directory per job, so the original and both renditions go away
            # together whatever happens; the file is never left behind on a decode
            # error, a lost claim or a Ctrl-C.
            workdir = ""
            try:
                if not asset_id:
                    raise RuntimeError("media-thumb job without an assetId")
                workdir = tempfile.mkdtemp(dir=args.tmp_dir or None,
                                           prefix=f"media-thumb-{jid}-")
                src = os.path.join(workdir, "original")
                with open(src, "wb") as sink:
                    size = download_original(client, f"/api/assets/{asset_id}/original",
                                             sink, args.max_bytes)
                kind = job_kind(payload)
                rendered = render_job(src, kind, workdir, SIZES, args.quality, args.ffmpeg)
                sizes = []
                for name, _edge in SIZES:
                    path = rendered.get(name)
                    if not path:
                        continue
                    with open(path, "rb") as jpeg:
                        upload_jpeg(client, thumbnail_path(jid, name, args.worker_id,
                                                           claim_token),
                                    jpeg.read())
                    sizes.append(name)
                client.json("POST", f"/api/jobs/{jid}/result",
                            {"workerId": args.worker_id, "claimToken": claim_token,
                             "result": {"sizes": sizes}})
                total += 1
                log(f"done {kind.lower()} {asset_id} ({size} bytes): {', '.join(sizes)}")
            except HTTPStatusError as e:
                if e.code == 409:
                    log(f"claim lost on {jid}; conforming to the new owner")
                    continue
                log(f"failed {jid} ({asset_id}): {e}")
                report_failure(jid, claim_token, str(e)[:300])
            except Exception as e:
                log(f"failed {jid} ({asset_id}): {e}")
                report_failure(jid, claim_token, str(e)[:300])
            finally:
                if workdir:
                    shutil.rmtree(workdir, ignore_errors=True)

        if args.once:
            return 0

    stop_heartbeat.set()
    log(f"stopped ({total} assets processed)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
