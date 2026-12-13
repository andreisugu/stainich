#!/usr/bin/env python3
"""Stainich CLIP worker (Immich's "clip" task, offloaded).

Two job types:
  clip       image -> 512-d embedding (ViT-B/32 visual encoder ONNX)
  clip-text  search query -> 512-d embedding (textual encoder + CLIP BPE)

--types (env JOB_TYPES) picks which of the two this worker serves. Each half is
fetched and loaded only when it is in the list, so a text-only worker never holds
the visual encoder and the BPE tables it cannot use, and an image-only worker
never holds the textual encoder: roughly half the RSS either way.

The server stores only BLOBs and ranks by cosine; no model touches the VM. The
text side answers smart-search queries: the worker polls quickly so an online
worker can answer inside the API's ~0.9 s budget, and the server caches the
embedding so later searches are instant.

Models (not bundled, fetch on the worker / Colab):
  --image-model  vit-b-32-openai-visual.onnx   (224x224, 512-d out)
  --text-model   vit-b-32-openai-textual.onnx
  --vocab        vit-b-32-openai-vocab.json    (CLIP BPE vocab)
  --merges       vit-b-32-openai-merges.txt    (CLIP BPE merges)

The defaults are Immich's own `ViT-B-32__openai` ONNX export, because the
embedding space has to match the one Immich's ML container produces: the older
default (`Xenova/clip-vit-base-patch32`, quantised) embedded into a *different*
space, and a photo scored cosine -0.01 against Immich's vector for the same
image instead of 0.999. Both towers must come from this one checkpoint -- a
visual encoder from one export and a textual encoder from another match nothing.

On Colab pass --image-model-url/--text-model-url/--vocab-url/--merges-url and the
worker downloads them into --model-dir before claiming jobs, under filenames
keyed by the model, so a --model-dir left over from the Xenova export is never
silently reused. Inference runs on onnxruntime (CUDA build when it installs);
OpenCV is only used to decode and preprocess images.

Config (env or --flags): STAINICH_URL / STAINICH_KEY(_FILE) / WORKER_ID / LEASE.
"""

import argparse
import http.client
import io
import json
import os
import re
import signal
import socket
import sys
import threading
import time
import urllib.parse
import urllib.request

import subprocess


def _ensure_runtime():
    """Make the script self-bootstrapping so `colab run --gpu T4 worker.py` works.

    On a fresh Colab VM the ONNX runtime and OpenCV are missing: install them,
    then re-exec this same file so the real imports below succeed. The CUDA build
    is preferred (a T4 is the whole point of the Colab hop) and falls back to the
    CPU build when it refuses to install.
    """
    try:
        import cv2  # noqa: F401
        import numpy  # noqa: F401
        import onnxruntime  # noqa: F401
        return
    except ImportError:
        pass
    if os.getenv("STAINICH_CLIP_BOOTSTRAPPED"):
        raise SystemExit("runtime deps missing even after bootstrap; "
                         "install numpy, opencv-python-headless and onnxruntime by hand")
    pkgs = ["numpy", "opencv-python-headless", "pillow"]
    for candidate in ("onnxruntime-gpu", "onnxruntime"):
        try:
            subprocess.check_call([sys.executable, "-m", "pip", "install", "-q",
                                   candidate, *pkgs])
            break
        except subprocess.CalledProcessError:
            # log() is defined further down; this runs before it exists.
            print(f"[clip-worker] pip install {candidate} failed; trying the next runtime",
                  file=sys.stderr, flush=True)
    os.environ["STAINICH_CLIP_BOOTSTRAPPED"] = "1"
    os.execv(sys.executable, [sys.executable, os.path.abspath(__file__), *sys.argv[1:]])


_ensure_runtime()

import cv2
import numpy as np

CLIP_MEAN = (0.48145466, 0.4578275, 0.40821073)
CLIP_STD = (0.26862954, 0.26130258, 0.27577711)

# Immich's official CLIP export: same weights, same preprocessing and the same
# 512-d space as Immich's own ML container, so a vector written here is comparable
# with the vectors the server already holds. Override with
# --image-model-url/--text-model-url (or the CLIP_*_URL env vars) to use another
# export, but keep both towers from the same checkpoint.
_HF_CLIP = "https://huggingface.co/immich-app/ViT-B-32__openai/resolve/main"
DEFAULT_IMAGE_MODEL_URL = f"{_HF_CLIP}/visual/model.onnx"
DEFAULT_TEXT_MODEL_URL = f"{_HF_CLIP}/textual/model.onnx"
DEFAULT_VOCAB_URL = f"{_HF_CLIP}/textual/vocab.json"
DEFAULT_MERGES_URL = f"{_HF_CLIP}/textual/merges.txt"

# Staged filenames carry the model key. A --model-dir that still holds the old
# Xenova `visual.onnx` / `textual.onnx` must never be reused as if it were this
# export: that silently produced vectors in another embedding space, which is the
# whole bug this default fixes (docs/release-todo.md 5).
MODEL_FILES = {
    "image_model": "vit-b-32-openai-visual.onnx",
    "text_model": "vit-b-32-openai-textual.onnx",
    "vocab": "vit-b-32-openai-vocab.json",
    "merges": "vit-b-32-openai-merges.txt",
}

# ONNX Runtime input declarations, mapped to the numpy dtype to feed them.
_INPUT_DTYPES = {
    "float16": np.float16,
    "float32": np.float32,
    "int32": np.int32,
    "int64": np.int64,
}

# CLIP's pre-tokenizer is a Unicode pattern; this covers search-query text.
TOKEN_RE = re.compile(r"<\|startoftext\|>|<\|endoftext\|>|[\w]+|['\".,!?;:()\[\]-]", re.UNICODE)


def log(msg):
    print(f"[clip-worker {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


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


def bytes_to_unicode():
    """GPT-2 byte <-> printable unicode table (CLIP shares this mapping)."""
    bs = list(range(ord("!"), ord("~") + 1)) + list(range(ord("¡"), ord("¬") + 1)) + list(range(ord("®"), ord("ÿ") + 1))
    cs = bs[:]
    n = 0
    for b in range(256):
        if b not in bs:
            bs.append(b)
            cs.append(256 + n)
            n += 1
    return dict(zip(bs, (chr(c) for c in cs)))


class Tokenizer:
    """Minimal CLIP BPE tokenizer (vocab.json + merges.txt, 77-token context).

    Follows the reference GPT-2/CLIP algorithm: a word is byte-encoded into the
    printable unicode alphabet, its last character carries the end-of-word marker
    (`</w>`, which is what entries in merges.txt refer to), merges are applied
    lowest-rank first, and each resulting piece maps to one vocab id.
    """

    END_OF_WORD = "</w>"

    def __init__(self, vocab_path, merges_path, context=77):
        with open(vocab_path, encoding="utf-8") as f:
            self.encoder = json.load(f)
        self.byte_encoder = bytes_to_unicode()
        with open(merges_path, encoding="utf-8") as f:
            merges = [line.split() for line in f.read().splitlines()[1:] if line.strip()]
        self.ranks = {tuple(m): i for i, m in enumerate(merges)}
        self.bos = self.encoder["<|startoftext|>"]
        self.eos = self.encoder["<|endoftext|>"]
        self.context = context
        self._cache = {}

    def _bpe(self, token):
        if not token:
            return []
        if token in self._cache:
            return self._cache[token]
        word = list(token[:-1]) + [token[-1] + self.END_OF_WORD]
        pairs = {(word[i], word[i + 1]) for i in range(len(word) - 1)}
        while pairs:
            pair = min(pairs, key=lambda p: self.ranks.get(p, float("inf")))
            if pair not in self.ranks:
                break
            first, second = pair
            merged = []
            i = 0
            while i < len(word):
                if i < len(word) - 1 and word[i] == first and word[i + 1] == second:
                    merged.append(first + second)
                    i += 2
                else:
                    merged.append(word[i])
                    i += 1
            word = merged
            pairs = {(word[i], word[i + 1]) for i in range(len(word) - 1)}
        self._cache[token] = word
        return word

    def encode(self, text):
        text = " ".join(text.strip().split()).lower()
        ids = [self.bos]
        for token in TOKEN_RE.findall(text):
            if token.startswith("<|"):
                ids.append(self.encoder[token])
                continue
            word = "".join(self.byte_encoder[b] for b in token.encode("utf-8"))
            for piece in self._bpe(word):
                piece_id = self.encoder.get(piece)
                if piece_id is None:
                    # Unknown piece: fall back to per-character ids rather than
                    # dropping the word from the query. `piece` is already in the
                    # byte_encoder alphabet, so it is re-encoded here, not from
                    # ord(ch) -- a remapped byte (ord >= 256) has no byte key,
                    # and "</w>" is a marker, not four characters.
                    had_eow = piece.endswith(self.END_OF_WORD)
                    body = piece[:-len(self.END_OF_WORD)] if had_eow else piece
                    for idx, ch in enumerate(body):
                        sym = ch + self.END_OF_WORD if (had_eow and idx == len(body) - 1) else ch
                        cid = self.encoder.get(sym)
                        if cid is None:
                            cid = self.encoder.get(ch)
                        if cid is not None:
                            ids.append(cid)
                else:
                    ids.append(piece_id)
        ids = ids[: self.context - 1] + [self.eos]
        return ids


def _fetch(url, dest):
    """Download a model once (used on Colab where nothing is pre-staged)."""
    if not url:
        return dest
    if os.path.isfile(dest) and os.path.getsize(dest) > 0:
        return dest
    os.makedirs(os.path.dirname(dest) or ".", exist_ok=True)
    log(f"downloading {url} -> {dest}")
    with urllib.request.urlopen(url, timeout=600) as resp, open(dest, "wb") as out:
        while True:
            chunk = resp.read(1 << 20)
            if not chunk:
                break
            out.write(chunk)
    return dest


def input_dtype(inp, default):
    """numpy dtype to feed one ONNX input, from its `tensor(float16)` type."""
    declared = (getattr(inp, "type", "") or "").strip()
    if declared.startswith("tensor(") and declared.endswith(")"):
        declared = declared[len("tensor("):-1]
    return _INPUT_DTYPES.get(declared, default)


class Encoders:
    """ONNX Runtime front end for the two CLIP encoders.

    OpenCV's DNN importer cannot read a real CLIP export (it chokes on the
    dynamic `Shape` nodes), and its blobs are float-only while the text encoder
    wants int64 token ids, so onnxruntime owns the inference here.

    Either half may be absent: `--types clip-text` loads only the textual encoder
    and its tokenizer, `--types clip` only the visual one. Callers that ask for a
    half the worker does not serve get a clear error instead of a None crash.
    """

    def __init__(self, image_model="", text_model="", tokenizer=None, threads=None):
        import onnxruntime as ort

        available = ort.get_available_providers()
        self.providers = [p for p in ("CUDAExecutionProvider", "CPUExecutionProvider")
                          if p in available]
        log(f"onnxruntime {ort.__version__} providers={self.providers}")
        if threads is None:
            threads = default_threads()
        self.threads = int(threads)
        self.image_sess = self.text_sess = None
        self.tokenizer = tokenizer
        if image_model:
            self.image_sess = ort.InferenceSession(
                image_model, sess_options=self._options(ort), providers=self.providers
            )
            image_in = self.image_sess.get_inputs()[0]
            self.image_input = image_in.name
            self.image_dtype = input_dtype(image_in, np.float32)
        if text_model:
            if tokenizer is None:
                raise RuntimeError("the textual encoder needs a tokenizer (--vocab/--merges)")
            self.text_sess = ort.InferenceSession(
                text_model, sess_options=self._options(ort), providers=self.providers
            )
            inputs = self.text_sess.get_inputs()
            self.text_input = inputs[0].name
            # Immich's own export feeds one int32 input named `text`, and a hard
            # coded int64 there is rejected outright ("expected tensor(int32)").
            # Other exports declare int64 ids plus an attention_mask, so the dtype
            # and every extra input are read off the model instead of assumed.
            self.text_dtype = input_dtype(inputs[0], np.int64)
            self.text_masks = [(inp.name, input_dtype(inp, np.int64)) for inp in inputs[1:]]

    def _options(self, ort):
        """Cap the CPU appetite.

        Default onnxruntime grabs one thread per core and lets parallel graph
        branches run concurrently, which on a shared laptop (or next to cv2's own
        pool) oversubscribes the CPU and inflates RSS for no latency win on one
        224x224 image. One inter-op thread plus a small intra-op pool keeps a batch
        of 2 inside a couple of cores; the arenas and mem patterns are kept so the
        per-job allocations are reused instead of returned to the OS.
        """
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = self.threads
        opts.inter_op_num_threads = 1
        opts.enable_mem_pattern = True
        opts.enable_cpu_mem_arena = True
        return opts

    def image_embedding(self, image_bytes):
        if self.image_sess is None:
            raise RuntimeError("no visual encoder loaded (start with --types clip)")
        arr = np.frombuffer(image_bytes, dtype=np.uint8)
        img = cv2.imdecode(arr, cv2.IMREAD_COLOR)
        if img is None:
            raise RuntimeError("could not decode image")
        # open_clip's preprocess_cfg: resize the shortest side to 224 with bicubic
        # interpolation, center-crop 224x224, then CLIP's per-channel mean/std.
        # That is what visual/preprocess_cfg.json in the export declares
        # ("interpolation": "bicubic", "resize_mode": "shortest"), and INTER_AREA
        # here produced visibly different vectors from Immich's for the same photo.
        h, w = img.shape[:2]
        scale = 224 / min(h, w)
        resized = cv2.resize(img, (max(224, int(round(w * scale))), max(224, int(round(h * scale)))),
                             interpolation=cv2.INTER_CUBIC)
        ch, cw = resized.shape[:2]
        top, left = (ch - 224) // 2, (cw - 224) // 2
        crop = resized[top : top + 224, left : left + 224]
        rgb = cv2.cvtColor(crop, cv2.COLOR_BGR2RGB).astype(np.float32) / 255.0
        normed = (rgb - np.array(CLIP_MEAN, dtype=np.float32)) / np.array(CLIP_STD, dtype=np.float32)
        # The repo ships an fp16 visual encoder too (visual/fp16/model.onnx), and it
        # rejects a float32 blob: "Unexpected input data type".
        blob = normed.transpose(2, 0, 1)[None, ...].astype(self.image_dtype)
        out = self.image_sess.run(None, {self.image_input: blob})[0]
        return self._normalize(out)

    def text_embedding(self, query):
        if self.text_sess is None:
            raise RuntimeError("no textual encoder loaded (start with --types clip-text)")
        ids = self.tokenizer.encode(query)
        tokens = np.zeros((1, self.tokenizer.context), dtype=self.text_dtype)
        tokens[0, : len(ids)] = ids
        feed = {self.text_input: tokens}
        if self.text_masks:
            # 1 for every real token (SOT and EOT included), 0 for the padding, in
            # whatever dtype that input declares.
            mask = np.zeros((1, self.tokenizer.context), dtype=self.text_dtype)
            mask[0, : len(ids)] = 1
            for name, dtype in self.text_masks:
                feed[name] = mask.astype(dtype)
        out = self.text_sess.run(None, feed)[0]
        return self._normalize(out)

    @staticmethod
    def _normalize(vec):
        v = np.asarray(vec, dtype=np.float32).ravel()
        norm = float(np.linalg.norm(v))
        if norm > 0:
            v = v / norm
        return [round(float(x), 6) for x in v]


JOB_TYPES = ("clip", "clip-text")


def parse_types(value):
    """`clip,clip-text` -> the ordered job types this worker serves.

    Normalizing through JOB_TYPES keeps the claim request stable across argument
    order, and a typo fails at startup instead of silently claiming nothing.
    """
    types = [t.strip() for t in str(value).split(",") if t.strip()]
    if not types:
        raise ValueError("no job types given; expected a subset of clip,clip-text")
    unknown = sorted(set(types) - set(JOB_TYPES))
    if unknown:
        raise ValueError(f"unknown job type(s): {', '.join(unknown)}; "
                         f"choose from {', '.join(JOB_TYPES)}")
    return [t for t in JOB_TYPES if t in types]


def default_threads():
    """ONNX Runtime intra-op threads: enough for one 224x224 image, no more."""
    return min(4, os.cpu_count() or 2)


def poll_ceiling(args, need_text):
    """How far the idle poll may back off.

    A worker that answers `clip-text` sits inside the API's ~0.9 s smart-search
    budget, so it must never be asleep for long. A worker that only embeds images
    has no such deadline: its jobs arrive from uploads and backfills, and 10 s of
    extra latency costs nothing while cutting the claim traffic by 20x.
    """
    fast = max(0.05, float(args.poll))
    ceiling = float(args.max_poll) if args.max_poll else (2.0 if need_text else 10.0)
    return max(fast, ceiling)


def build_arg_parser():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("STAINICH_URL")
                                     or os.getenv("PICLITE_URL") or "http://stainich.example:2283")
    ap.add_argument("--key-file", default=os.getenv("STAINICH_KEY_FILE") or os.getenv("PICLITE_KEY_FILE") or "")
    default_id = os.getenv("WORKER_ID") or f"{socket.gethostname()}-{os.getpid()}"
    ap.add_argument("--worker-id", default=default_id)
    # On Colab nothing is pre-staged: point these at model URLs and the worker
    # downloads them into /content/models before starting. The defaults are the
    # public quantized ViT-B/32 encoders (~150 MiB total) so `colab run` works
    # with no model flags at all.
    ap.add_argument("--model-dir", default=os.getenv("CLIP_MODEL_DIR", "/content/models"))
    ap.add_argument("--image-model-url",
                    default=os.getenv("CLIP_IMAGE_MODEL_URL", DEFAULT_IMAGE_MODEL_URL))
    ap.add_argument("--text-model-url",
                    default=os.getenv("CLIP_TEXT_MODEL_URL", DEFAULT_TEXT_MODEL_URL))
    ap.add_argument("--vocab-url", default=os.getenv("CLIP_VOCAB_URL", DEFAULT_VOCAB_URL))
    ap.add_argument("--merges-url", default=os.getenv("CLIP_MERGES_URL", DEFAULT_MERGES_URL))
    ap.add_argument("--image-model", default=os.getenv("CLIP_IMAGE_MODEL", ""))
    ap.add_argument("--text-model", default=os.getenv("CLIP_TEXT_MODEL", ""))
    ap.add_argument("--vocab", default=os.getenv("CLIP_VOCAB", ""))
    ap.add_argument("--merges", default=os.getenv("CLIP_MERGES", ""))
    ap.add_argument("--types", type=parse_types,
                    default=os.getenv("JOB_TYPES", "clip,clip-text"),
                    help="comma-separated job types this worker serves: "
                         "clip, clip-text or both (default both)")
    ap.add_argument("--batch", type=int, default=int(os.getenv("BATCH", "2")))
    # CLIP resizes to 224x224 anyway, so ask for the smallest rendition: the
    # thumbnail is Stainich's EXIF-embedded preview (instant, no full-res decode),
    # while `preview` decodes a 12-24 MP original to hand back 1440 px.
    ap.add_argument("--size", default=os.getenv("THUMB_SIZE", "thumbnail"))
    ap.add_argument("--threads", type=int,
                    default=int(os.getenv("ORT_THREADS") or default_threads()),
                    help="onnxruntime intra-op threads (default min(4, cpus))")
    ap.add_argument("--poll", type=float, default=float(os.getenv("POLL", "0.5")),
                    help="fastest idle sleep seconds; keep small so smart search "
                         "finds a worker inside the API's budget")
    ap.add_argument("--max-poll", type=float,
                    default=float(os.getenv("POLL_MAX") or 0) or None,
                    help="idle backoff ceiling (default 2 s when serving clip-text, "
                         "10 s when serving images only)")
    ap.add_argument("--lease", type=int, default=int(os.getenv("LEASE", "180")))
    ap.add_argument("--once", action="store_true")
    ap.add_argument("--drain", action="store_true",
                    help="exit once the queue stays empty (for on-demand/Colab sessions)")
    return ap


def missing_models(args, types):
    """(label, path) for every model file this mode needs and does not have."""
    wanted = []
    if "clip" in types:
        wanted.append(("image model", args.image_model))
    if "clip-text" in types:
        wanted.extend((("text model", args.text_model), ("vocab", args.vocab),
                       ("merges", args.merges)))
    return [(label, path) for label, path in wanted if not path or not os.path.isfile(path)]


def stage_models(args, types):
    """Download what this worker serves into --model-dir.

    Only the half in `types` is fetched: a text-only worker that also downloads
    the visual encoder spends ~335 MiB of VM disk on weights it will never load
    (the fp32 visual export is 351 MB, the textual one 254 MB). The destination
    names come from MODEL_FILES, so stale files from another export in the same
    directory are neither reused nor overwritten. An explicit
    --image-model/--text-model/--vocab/--merges wins verbatim.
    """
    if not args.model_dir:
        return
    sources = []
    if "clip" in types:
        sources.append(("image_model", args.image_model_url))
    if "clip-text" in types:
        sources.extend((("text_model", args.text_model_url), ("vocab", args.vocab_url),
                        ("merges", args.merges_url)))
    for attr, url in sources:
        if getattr(args, attr):
            continue
        dest = os.path.join(args.model_dir, MODEL_FILES[attr])
        setattr(args, attr, _fetch(url, dest))


def main(argv=None):
    args = build_arg_parser().parse_args(argv)
    types = args.types
    need_image = "clip" in types
    need_text = "clip-text" in types

    stage_models(args, types)

    missing = missing_models(args, types)
    for label, path in missing:
        log(f"missing {label}: {path or '(unset)'} — pass --image-model/--text-model/--vocab/--merges")
    if missing:
        return 2

    key = os.getenv("STAINICH_KEY") or os.getenv("PICLITE_KEY") or ""
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set STAINICH_KEY or STAINICH_KEY_FILE")
        return 2

    encoders = Encoders(
        image_model=args.image_model if need_image else "",
        text_model=args.text_model if need_text else "",
        tokenizer=Tokenizer(args.vocab, args.merges) if need_text else None,
        threads=args.threads,
    )
    client = KeepAliveClient(args.url, key)
    log(f"ready (worker={args.worker_id}, batch={args.batch}, types={','.join(types)}, "
        f"size={args.size}, threads={args.threads})")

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

    fast_poll = max(0.05, float(args.poll))
    max_poll = poll_ceiling(args, need_text)
    delay = fast_poll
    total = 0
    idle_polls = 0
    while running:
        try:
            claimed = client.json(
                "POST", "/api/jobs/claim",
                {"workerId": args.worker_id, "types": types,
                 "limit": args.batch, "leaseSeconds": args.lease},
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
            # Every empty claim is a write on a 1-vCPU SQLite server, so an idle
            # worker that asks twice a second costs 120 writes a minute all night.
            # Back off gently (x1.5) so a new job is still noticed within the
            # smart-search budget, and snap back to fast on the first claim.
            delay = min(max_poll, delay * 1.5)
            continue

        idle_polls = 0
        delay = fast_poll
        for job in claimed:
            if not running:
                break
            jid = job.get("id", "")
            job_type = job.get("type", "")
            asset_id = job.get("assetId", "")
            claim_token = job.get("claimToken", "")
            # Only clip-text sets this, and the log line below names the job
            # either way: an initialized value keeps a clip job with an empty
            # assetId from raising NameError after its result was already posted.
            query = ""
            try:
                if job_type == "clip-text":
                    # The server stores the query in the job payload.
                    detail = client.json("GET", f"/api/jobs/{jid}")
                    query = (detail.get("payload") or {}).get("query") or ""
                    if not query:
                        raise RuntimeError("clip-text job without a query payload")
                    vec = encoders.text_embedding(query)
                else:
                    img = client.bytes(f"/api/jobs/{jid}/image?size={args.size}")
                    vec = encoders.image_embedding(img)
                client.json("POST", f"/api/jobs/{jid}/result",
                            {"workerId": args.worker_id, "claimToken": claim_token,
                             "result": json.dumps({"embedding": vec})})
                total += 1
                log(f"done {job_type} {asset_id or query or jid}: {len(vec)}-d")
            except HTTPStatusError as e:
                if e.code == 409:
                    log(f"claim lost on {jid}; conforming to the new owner")
                    continue
                log(f"failed {jid}: {e}")
            except Exception as e:
                log(f"failed {jid}: {e}")
                try:
                    client.json("POST", f"/api/jobs/{jid}/fail",
                                {"workerId": args.worker_id, "claimToken": claim_token,
                                 "error": str(e)[:300]})
                except Exception as inner:
                    log(f"could not report failure: {inner}")

        if args.once:
            return 0

    stop_heartbeat.set()
    log(f"stopped ({total} jobs processed)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
