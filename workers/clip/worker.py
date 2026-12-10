#!/usr/bin/env python3
"""PicLite CLIP worker (Immich's "clip" task, offloaded).

Two job types:
  clip       image -> 512-d embedding (ViT-B/32 visual encoder ONNX)
  clip-text  search query -> 512-d embedding (textual encoder + CLIP BPE)

The server stores only BLOBs and ranks by cosine; no model touches the VM. The
text side answers smart-search queries: the worker polls quickly so an online
worker can answer inside the API's ~0.9 s budget, and the server caches the
embedding so later searches are instant.

Models (not bundled, fetch on the worker / Colab):
  --image-model  visual.onnx   (e.g. clip-vit-b32 visual, 224x224, 512-d out)
  --text-model   textual.onnx
  --vocab        vocab.json    (CLIP BPE vocab)
  --merges       merges.txt    (CLIP BPE merges)

Config (env or --flags): PICLITE_URL / PICLITE_KEY(_FILE) / WORKER_ID / LEASE.
"""

import argparse
import io
import json
import os
import re
import signal
import socket
import sys
import threading
import time
import urllib.error
import urllib.request

import cv2
import numpy as np

CLIP_MEAN = (0.48145466, 0.4578275, 0.40821073)
CLIP_STD = (0.26862954, 0.26130258, 0.27577711)

# CLIP's pre-tokenizer is a Unicode pattern; this covers search-query text.
TOKEN_RE = re.compile(r"<\|startoftext\|>|<\|endoftext\|>|[\w]+|['\".,!?;:()\[\]-]", re.UNICODE)


def log(msg):
    print(f"[clip-worker {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


class HTTPStatusError(RuntimeError):
    def __init__(self, code, path, body):
        super().__init__(f"HTTP {code} on {path}: {body[:200]!r}")
        self.code = code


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
    """Minimal CLIP BPE tokenizer (vocab.json + merges.txt, 77-token context)."""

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

    def _bpe(self, token):
        word = list(token)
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
        return word

    def encode(self, text):
        text = " ".join(text.strip().split()).lower()
        ids = [self.bos]
        for token in TOKEN_RE.findall(text):
            for piece in self._bpe(token):
                for ch in piece:
                    if ch in self.encoder:
                        ids.append(self.encoder[ch])
                    elif ch in piece:
                        ids.append(self.encoder[self.byte_encoder[ord(ch)]])
        ids = ids[: self.context - 1] + [self.eos]
        return ids


class Encoders:
    def __init__(self, image_model, text_model, tokenizer):
        self.image_net = cv2.dnn.readNetFromONNX(image_model)
        self.text_net = cv2.dnn.readNetFromONNX(text_model)
        self.tokenizer = tokenizer

    def image_embedding(self, image_bytes):
        arr = np.frombuffer(image_bytes, dtype=np.uint8)
        img = cv2.imdecode(arr, cv2.IMREAD_COLOR)
        if img is None:
            raise RuntimeError("could not decode image")
        # Shortest-side resize then center crop, as CLIP preprocessing does.
        h, w = img.shape[:2]
        scale = 224 / min(h, w)
        resized = cv2.resize(img, (max(224, int(round(w * scale))), max(224, int(round(h * scale)))),
                             interpolation=cv2.INTER_AREA)
        ch, cw = resized.shape[:2]
        top, left = (ch - 224) // 2, (cw - 224) // 2
        crop = resized[top : top + 224, left : left + 224]
        rgb = cv2.cvtColor(crop, cv2.COLOR_BGR2RGB).astype(np.float32) / 255.0
        normed = (rgb - np.array(CLIP_MEAN, dtype=np.float32)) / np.array(CLIP_STD, dtype=np.float32)
        blob = normed.transpose(2, 0, 1)[None, ...]
        self.image_net.setInput(blob)
        return self._normalize(self.image_net.forward())

    def text_embedding(self, query):
        ids = self.tokenizer.encode(query)
        tokens = np.zeros((1, self.tokenizer.context), dtype=np.int32)
        tokens[0, : len(ids)] = ids
        self.text_net.setInput(tokens)
        return self._normalize(self.text_net.forward())

    @staticmethod
    def _normalize(vec):
        v = np.asarray(vec, dtype=np.float32).ravel()
        norm = float(np.linalg.norm(v))
        if norm > 0:
            v = v / norm
        return [round(float(x), 6) for x in v]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("PICLITE_URL", "http://100.64.0.10:2283"))
    ap.add_argument("--key-file", default=os.getenv("PICLITE_KEY_FILE", ""))
    default_id = os.getenv("WORKER_ID") or f"{socket.gethostname()}-{os.getpid()}"
    ap.add_argument("--worker-id", default=default_id)
    ap.add_argument("--image-model", default=os.getenv("CLIP_IMAGE_MODEL", ""))
    ap.add_argument("--text-model", default=os.getenv("CLIP_TEXT_MODEL", ""))
    ap.add_argument("--vocab", default=os.getenv("CLIP_VOCAB", ""))
    ap.add_argument("--merges", default=os.getenv("CLIP_MERGES", ""))
    ap.add_argument("--batch", type=int, default=int(os.getenv("BATCH", "2")))
    ap.add_argument("--size", default=os.getenv("THUMB_SIZE", "preview"))
    ap.add_argument("--poll", type=float, default=float(os.getenv("POLL", "0.3")),
                    help="idle sleep seconds; keep small so smart search finds a worker")
    ap.add_argument("--lease", type=int, default=int(os.getenv("LEASE", "180")))
    ap.add_argument("--once", action="store_true")
    args = ap.parse_args()

    for label, path in (("image model", args.image_model), ("text model", args.text_model),
                        ("vocab", args.vocab), ("merges", args.merges)):
        if not path or not os.path.isfile(path):
            log(f"missing {label}: {path or '(unset)'} — pass --image-model/--text-model/--vocab/--merges")
            return 2

    key = os.getenv("PICLITE_KEY", "")
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set PICLITE_KEY or PICLITE_KEY_FILE")
        return 2

    encoders = Encoders(args.image_model, args.text_model, Tokenizer(args.vocab, args.merges))
    log(f"ready (worker={args.worker_id}, batch={args.batch})")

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

    total = 0
    while running:
        try:
            claimed = http_json(
                args.url, key, "POST", "/api/jobs/claim",
                {"workerId": args.worker_id, "types": ["clip", "clip-text"],
                 "limit": args.batch, "leaseSeconds": args.lease},
            ).get("jobs", [])
        except Exception as e:
            log(f"claim failed: {e}")
            if args.once:
                return 1
            time.sleep(1.0)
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
            job_type = job.get("type", "")
            asset_id = job.get("assetId", "")
            claim_token = job.get("claimToken", "")
            try:
                if job_type == "clip-text":
                    # The server stores the query in the job payload.
                    detail = http_json(args.url, key, "GET", f"/api/jobs/{jid}")
                    query = (detail.get("payload") or {}).get("query") or ""
                    if not query:
                        raise RuntimeError("clip-text job without a query payload")
                    vec = encoders.text_embedding(query)
                else:
                    img = http_bytes(args.url, key, f"/api/jobs/{jid}/image?size={args.size}")
                    vec = encoders.image_embedding(img)
                http_json(args.url, key, "POST", f"/api/jobs/{jid}/result",
                          {"workerId": args.worker_id, "claimToken": claim_token,
                           "result": json.dumps({"embedding": vec})})
                total += 1
                log(f"done {job_type} {asset_id or query}: {len(vec)}-d")
            except HTTPStatusError as e:
                if e.code == 409:
                    log(f"claim lost on {jid}; conforming to the new owner")
                    continue
                log(f"failed {jid}: {e}")
            except Exception as e:
                log(f"failed {jid}: {e}")
                try:
                    http_json(args.url, key, "POST", f"/api/jobs/{jid}/fail",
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
