#!/usr/bin/env python3
"""Tests for the offloaded workers. Standard library only.

    python3 -m unittest discover -s workers -p 'test_*.py' -v

The ML stack is not installed on the machine that runs these, and it is not
needed: cv2/numpy/onnxruntime/rapidocr are stubbed just enough to import the
worker modules, and the HTTP behaviour is proven against real sockets on
127.0.0.1 rather than a mocked library, because the whole point of
KeepAliveClient is what happens on the wire.

Covered:
  * KeepAliveClient (every copy, and that the copies stay identical) reuses one
    TCP connection for five mixed requests, forwards x-api-key and the JSON
    content type, raises HTTPStatusError with code/path/body, transparently
    reconnects when the peer dropped the idle socket, keeps one socket per
    thread, and honours https/base-path/port in the base URL.
  * The CLIP worker's CLI: --types selects which half is required (never the
    visual encoder for clip-text), --size defaults to thumbnail, --threads and
    the --poll/--max-poll ceiling follow the documented defaults.
  * The clip worker's claim loop finishes a job whose assetId is empty, and its
    tokenizer re-encodes a piece missing from the vocab instead of raising or
    emitting the characters of "</w>".
  * Encoders/Embedder hand onnxruntime a session bounded to one inter-op thread
    and a small intra-op pool; the unused half of CLIP is never loaded.
  * Detector letterboxes into one reused canvas instead of allocating per photo.
  * All three worker scripts byte-compile.
"""

import contextlib
import http.server
import importlib.util
import inspect
import io
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import types
import unittest
from pathlib import Path
from unittest import mock

# Loading the workers would otherwise leave __pycache__ inside the tree.
sys.dont_write_bytecode = True

WORKERS = Path(__file__).resolve().parent


# --------------------------------------------------------------------------
# Import the workers without their ML dependencies
# --------------------------------------------------------------------------


class _StubModule(types.ModuleType):
    """Stand-in for a heavy dependency that is absent in CI."""


class _NumpyStub(_StubModule):
    """Just enough numpy to import the modules and build constant arrays."""

    uint8 = "uint8"
    uint16 = "uint16"
    float32 = "float32"
    int64 = "int64"

    def array(self, obj, dtype=None):
        return obj

    def asarray(self, obj, dtype=None):
        return obj

    def zeros(self, shape, dtype=None):
        return []

    def frombuffer(self, buf, dtype=None):
        return []


def _install_stubs():
    for name in ("cv2", "onnxruntime"):
        if name not in sys.modules:
            stub = _StubModule(name)
            if name == "cv2":
                stub.IMREAD_COLOR = 1
                stub.INTER_AREA = 3
            sys.modules[name] = stub
    if "numpy" not in sys.modules:
        sys.modules["numpy"] = _NumpyStub("numpy")
    if "rapidocr_onnxruntime" not in sys.modules:
        stub = _StubModule("rapidocr_onnxruntime")
        stub.RapidOCR = object
        sys.modules["rapidocr_onnxruntime"] = stub


def _load(name):
    spec = importlib.util.spec_from_file_location(f"{name}_worker", WORKERS / name / "worker.py")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


_install_stubs()
CLIP = _load("clip")
FACE = _load("face")
OCR = _load("ocr")
WORKER_MODULES = {"clip": CLIP, "face": FACE, "ocr": OCR}


# --------------------------------------------------------------------------
# A local Stainich stand-in that speaks HTTP/1.1 keep-alive
# --------------------------------------------------------------------------


class _Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # keep-alive needs a 1.1 response

    def setup(self):
        super().setup()
        self.server.connections += 1

    def log_message(self, *args):
        pass  # the tests print enough

    def _reply(self, status, payload, content_type="application/json"):
        body = payload if isinstance(payload, bytes) else json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _record(self):
        self.server.paths.append(self.path)
        self.server.content_types.append(self.headers.get("Content-Type"))

    def do_GET(self):
        self._record()
        if self.path.endswith("/boom"):
            self._reply(500, b"boom: no such thing")
        elif self.path.endswith("/bytes"):
            self._reply(200, b"\x00\x01\x02", content_type="application/octet-stream")
        else:
            self._reply(200, {"path": self.path, "key": self.headers.get("x-api-key")})

    def do_POST(self):
        self._record()
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length)
        if self.path.endswith("/boom"):
            self._reply(400, b"bad request body")
            return
        self._reply(200, {"echo": json.loads(raw or b"{}"),
                          "key": self.headers.get("x-api-key")})


class _Server(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        super().__init__(("127.0.0.1", 0), _Handler)
        self.connections = 0
        self.paths = []
        self.content_types = []


class _ClosingServer:
    """Answers one request per connection, then closes without saying so.

    This is the failure KeepAliveClient has to survive in the field: a server (or
    a NAT box, or a VPN) that drops the idle socket and never sends
    `Connection: close`, so the client only finds out on its next request.
    """

    def __init__(self):
        self.sock = socket.socket()
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(8)
        self.port = self.sock.getsockname()[1]
        self.connections = 0
        self._thread = threading.Thread(target=self._serve, daemon=True)

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, *_exc):
        self.sock.close()

    def _serve(self):
        while True:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                return
            self.connections += 1
            with conn:
                request = b""
                while b"\r\n\r\n" not in request:
                    chunk = conn.recv(4096)
                    if not chunk:
                        break
                    request += chunk
                body = json.dumps({"served": self.connections}).encode("utf-8")
                conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
                             b"Content-Length: " + str(len(body)).encode() + b"\r\n\r\n" + body)


class KeepAliveClientTestMixin:
    """Runs against each worker's own copy of KeepAliveClient."""

    worker = None  # set by the subclasses

    def setUp(self):
        self.server = _Server()
        threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01},
                         daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.clients = []
        self.addCleanup(self._close_clients)

    def _close_clients(self):
        for client in self.clients:
            client.close()

    def new_client(self, base):
        client = self.worker.KeepAliveClient(base, "secret-key")
        self.clients.append(client)
        return client

    def client(self, path=""):
        return self.new_client(f"http://127.0.0.1:{self.server.server_port}{path}")

    def test_five_mixed_requests_share_one_connection(self):
        client = self.client("/api")
        client.json("GET", "/ping")
        client.json("POST", "/jobs/claim", {"workerId": "w", "limit": 2})
        self.assertEqual(client.bytes("/jobs/1/image/bytes"), b"\x00\x01\x02")
        client.json("POST", "/jobs/1/result", {"result": "[]"})
        client.json("GET", "/ping")

        self.assertEqual(self.server.connections, 1)
        # The base path is preserved and every request reached the server once.
        self.assertEqual(self.server.paths, [
            "/api/ping",
            "/api/jobs/claim",
            "/api/jobs/1/image/bytes",
            "/api/jobs/1/result",
            "/api/ping",
        ])
        self.assertEqual(self.server.content_types.count("application/json"), 2)

    def test_api_key_and_json_body_reach_the_server(self):
        client = self.client("/api")
        reply = client.json("POST", "/jobs/claim", {"workerId": "w1", "limit": 4})
        self.assertEqual(reply["echo"], {"workerId": "w1", "limit": 4})
        self.assertEqual(reply["key"], "secret-key")
        self.assertEqual(self.server.content_types, ["application/json"])

    def test_status_errors_carry_code_path_and_body(self):
        client = self.client("/api")
        with self.assertRaises(self.worker.HTTPStatusError) as caught:
            client.json("GET", "/boom")
        self.assertEqual(caught.exception.code, 500)
        # HTTPStatusError reports the path the caller passed, as urllib did.
        self.assertIn("on /boom", str(caught.exception))
        self.assertIn("no such thing", caught.exception.body)

        # The bytes path reports failures the same way, and a 500 with a
        # Content-Length body leaves the socket reusable.
        with self.assertRaises(self.worker.HTTPStatusError) as caught:
            client.bytes("/boom")
        self.assertEqual(caught.exception.code, 500)
        self.assertEqual(self.server.connections, 1)

    def test_reconnects_when_the_peer_dropped_the_idle_socket(self):
        with _ClosingServer() as server:
            client = self.new_client(f"http://127.0.0.1:{server.port}")
            self.assertEqual(client.json("GET", "/api/ping"), {"served": 1})
            # One retry on a fresh socket, not an exception and not a storm.
            self.assertEqual(client.json("GET", "/api/ping"), {"served": 2})
            self.assertEqual(server.connections, 2)

    def test_each_thread_gets_its_own_connection(self):
        client = self.client("/api")
        barrier = threading.Barrier(3)
        replies, errors = [], []

        def hit():
            try:
                barrier.wait()
                replies.append(client.json("GET", "/ping"))
            except Exception as e:  # noqa: BLE001 - reported by the assertion
                errors.append(e)
            finally:
                client.close()

        threads = [threading.Thread(target=hit) for _ in range(3)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join(10)

        self.assertEqual(errors, [])
        self.assertEqual(len(replies), 3)
        self.assertEqual(self.server.connections, 3)

    def test_base_url_parts_are_preserved(self):
        client = self.new_client("https://stainich.example.net:8443/behind/proxy/")
        self.assertEqual(client.scheme, "https")
        self.assertEqual(client.host, "stainich.example.net")
        self.assertEqual(client.port, 8443)
        self.assertEqual(client.prefix, "/behind/proxy")

    def test_plain_http_keeps_the_scheme_default_port(self):
        client = self.new_client("http://127.0.0.1")
        self.assertIsNone(client.port)
        self.assertEqual(client.prefix, "")

    def test_rejects_a_url_without_a_supported_scheme(self):
        with self.assertRaises(ValueError):
            self.new_client("stainich.example:2283")


class ClipKeepAliveTest(KeepAliveClientTestMixin, unittest.TestCase):
    worker = CLIP


class FaceKeepAliveTest(KeepAliveClientTestMixin, unittest.TestCase):
    worker = FACE


class OcrKeepAliveTest(KeepAliveClientTestMixin, unittest.TestCase):
    worker = OCR


class KeepAliveCopiesTest(unittest.TestCase):
    """The client is duplicated on purpose; the copies must not drift."""

    METHODS = ("_open", "_connection", "close", "_send", "call", "json", "bytes", "_check")

    # The per-call default deadline is the one thing allowed to differ: the face
    # worker keeps its historical 30 s, clip and ocr their 60 s.
    DEFAULTS = (("timeout=30", "timeout=60"),)

    def test_the_three_copies_are_identical(self):
        for method in self.METHODS:
            sources = {}
            for name, module in WORKER_MODULES.items():
                source = inspect.getsource(getattr(module.KeepAliveClient, method))
                for old, new in self.DEFAULTS:
                    source = source.replace(old, new)
                sources[name] = source
            self.assertEqual(len(set(sources.values())), 1,
                             f"KeepAliveClient.{method} differs between workers: {sources}")

    def test_the_three_retry_sets_are_identical(self):
        retry_sets = {name: module._RECONNECT_ON for name, module in WORKER_MODULES.items()}
        self.assertEqual(len(set(retry_sets.values())), 1, retry_sets)

    def test_each_worker_still_ships_a_standalone_file(self):
        """No shared helper module: `colab run .../worker.py` copies one file."""
        for name, module in WORKER_MODULES.items():
            source = Path(module.__file__).read_text(encoding="utf-8")
            self.assertIn("class KeepAliveClient", source, name)
            self.assertNotIn("from workers", source, name)
            self.assertNotIn("import stainich", source, name)


# --------------------------------------------------------------------------
# CLIP worker: lazy model loading and the CLI surface
# --------------------------------------------------------------------------


class _FakeSessionOptions:
    def __init__(self):
        self.intra_op_num_threads = 0
        self.inter_op_num_threads = 0
        self.enable_mem_pattern = False
        self.enable_cpu_mem_arena = False


class _FakeSession:
    def __init__(self, path, sess_options=None, providers=None):
        self.path = path
        self.options = sess_options
        self.providers = providers

    def get_inputs(self):
        return [types.SimpleNamespace(name="input")]


class _FakeOnnxRuntime(types.ModuleType):
    """Records the sessions (and their SessionOptions) a worker creates."""

    def __init__(self):
        super().__init__("onnxruntime")
        self.__version__ = "0.0-test"
        self.sessions = []

    def get_available_providers(self):
        return ["CPUExecutionProvider"]

    def SessionOptions(self):
        return _FakeSessionOptions()

    def InferenceSession(self, path, sess_options=None, providers=None):
        session = _FakeSession(path, sess_options, providers)
        self.sessions.append(session)
        return session


# Env vars that would otherwise leak this developer's settings into the defaults.
_ENV_KEYS = ("THUMB_SIZE", "POLL", "POLL_MAX", "JOB_TYPES", "ORT_THREADS", "BATCH", "LEASE")


class ClipCliTest(unittest.TestCase):
    def setUp(self):
        env = mock.patch.dict(os.environ, {}, clear=False)
        env.start()
        self.addCleanup(env.stop)
        for key in list(os.environ):
            # PICLITE_* too: the workers fall back to the pre-rename names, so a
            # leftover variable in this shell would change the defaults.
            if key.startswith(("STAINICH_", "PICLITE_", "CLIP_", "WORKER_")) or key in _ENV_KEYS:
                del os.environ[key]

    def parse(self, *argv):
        return CLIP.build_arg_parser().parse_args([str(a) for a in argv])

    def test_size_defaults_to_the_thumbnail_rendition(self):
        # CLIP resizes to 224x224: pulling `preview` decoded a 12-24 MP original
        # to hand back 1440 px for nothing.
        self.assertEqual(self.parse().size, "thumbnail")

    def test_both_job_types_are_served_by_default(self):
        self.assertEqual(self.parse().types, ["clip", "clip-text"])

    def test_types_accepts_a_single_half(self):
        self.assertEqual(self.parse("--types", "clip-text").types, ["clip-text"])
        self.assertEqual(self.parse("--types", "clip").types, ["clip"])
        # Order is normalized so the claim request is stable.
        self.assertEqual(self.parse("--types", "clip-text,clip").types, ["clip", "clip-text"])

    def test_types_rejects_a_typo_at_startup(self):
        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit):
                self.parse("--types", "ocr")

    def test_text_only_mode_does_not_require_the_image_model(self):
        args = self.parse("--types", "clip-text", "--model-dir", "")
        labels = [label for label, _ in CLIP.missing_models(args, args.types)]
        self.assertEqual(labels, ["text model", "vocab", "merges"])

    def test_image_only_mode_does_not_require_the_tokenizer(self):
        args = self.parse("--types", "clip", "--model-dir", "")
        labels = [label for label, _ in CLIP.missing_models(args, args.types)]
        self.assertEqual(labels, ["image model"])

    def test_threads_and_poll_defaults(self):
        args = self.parse()
        self.assertEqual(args.threads, min(4, os.cpu_count() or 2))
        self.assertEqual(args.poll, 0.5)
        self.assertIsNone(args.max_poll)  # derived from the served types...

    def test_idle_ceiling_depends_on_what_the_worker_answers(self):
        args = self.parse()
        self.assertEqual(CLIP.poll_ceiling(args, need_text=True), 2.0)   # smart search
        self.assertEqual(CLIP.poll_ceiling(args, need_text=False), 10.0)  # images only
        explicit = self.parse("--max-poll", "7.5")
        self.assertEqual(CLIP.poll_ceiling(explicit, need_text=True), 7.5)

    def test_idle_ceiling_is_never_below_the_fast_poll(self):
        args = self.parse("--poll", "3", "--max-poll", "1")
        self.assertEqual(CLIP.poll_ceiling(args, need_text=True), 3.0)


class ClipEncoderTest(unittest.TestCase):
    def setUp(self):
        self.ort = _FakeOnnxRuntime()
        patched = mock.patch.dict(sys.modules, {"onnxruntime": self.ort})
        patched.start()
        self.addCleanup(patched.stop)

    def test_text_only_worker_never_opens_the_visual_encoder(self):
        encoders = CLIP.Encoders(text_model="textual.onnx", tokenizer=object(), threads=2)
        self.assertEqual([session.path for session in self.ort.sessions], ["textual.onnx"])
        self.assertIsNone(encoders.image_sess)

    def test_image_only_worker_never_opens_the_textual_encoder(self):
        encoders = CLIP.Encoders(image_model="visual.onnx", threads=3)
        self.assertEqual([session.path for session in self.ort.sessions], ["visual.onnx"])
        self.assertIsNone(encoders.text_sess)
        self.assertIsNone(encoders.tokenizer)

    def test_session_options_bound_onnx_threads(self):
        CLIP.Encoders(image_model="visual.onnx", threads=3)
        options = self.ort.sessions[0].options
        self.assertEqual(options.intra_op_num_threads, 3)
        self.assertEqual(options.inter_op_num_threads, 1)
        self.assertTrue(options.enable_mem_pattern)
        self.assertTrue(options.enable_cpu_mem_arena)

    def test_calling_a_half_that_was_not_loaded_fails_loudly(self):
        encoders = CLIP.Encoders(image_model="visual.onnx", threads=1)
        with self.assertRaises(RuntimeError):
            encoders.text_embedding("dog")
        encoders = CLIP.Encoders(text_model="textual.onnx", tokenizer=object(), threads=1)
        with self.assertRaises(RuntimeError):
            encoders.image_embedding(b"jpeg")

    def test_a_textual_encoder_without_a_tokenizer_is_refused(self):
        with self.assertRaises(RuntimeError):
            CLIP.Encoders(text_model="textual.onnx", threads=1)


# --------------------------------------------------------------------------
# Face worker: one letterbox canvas, bounded ONNX threads
# --------------------------------------------------------------------------


class _FakeCanvas:
    def __init__(self, shape):
        self.shape = shape
        self.fills = 0

    def fill(self, value):
        self.fills += 1

    def __setitem__(self, key, value):
        pass


class _FakeImage:
    def __init__(self, height, width):
        self.shape = (height, width, 3)


class FaceBufferTest(unittest.TestCase):
    def test_detector_letterboxes_into_one_reused_canvas(self):
        canvases = []
        detector = types.SimpleNamespace(
            detect=lambda canvas: (canvases.append(canvas), (True, None))[1])
        numpy = types.SimpleNamespace(
            uint8="uint8",
            float32="float32",
            frombuffer=lambda buf, dtype=None: [],
            zeros=lambda shape, dtype=None: _FakeCanvas(shape),
        )
        with tempfile.NamedTemporaryFile(suffix=".onnx") as model, \
                mock.patch.dict(sys.modules, {"numpy": numpy}), \
                mock.patch.multiple(FACE.cv2, create=True,
                                    imdecode=lambda arr, flag=None: _FakeImage(480, 640),
                                    resize=lambda img, size, interpolation=None:
                                    _FakeImage(size[1], size[0]),
                                    FaceDetectorYN=types.SimpleNamespace(
                                        create=lambda *a, **k: detector)):
            subject = FACE.Detector(model.name, 0.6, 0.3, 64)
            self.assertEqual(subject.boxes(b"first"), [])
            self.assertEqual(subject.boxes(b"second"), [])

        self.assertEqual(len(canvases), 2)
        self.assertIs(canvases[0], canvases[1])  # same buffer, not a 1.2 MB alloc
        self.assertEqual(canvases[0].fills, 2)   # and it is cleared between photos


class FaceEmbedderTest(unittest.TestCase):
    def test_embedder_bounds_onnx_threads(self):
        ort = _FakeOnnxRuntime()
        with tempfile.NamedTemporaryFile(suffix=".onnx") as model, \
                mock.patch.dict(sys.modules, {"onnxruntime": ort}):
            embedder = FACE.Embedder(model.name)

        options = ort.sessions[0].options
        self.assertEqual(embedder.size, 112)
        self.assertEqual(options.intra_op_num_threads, min(4, os.cpu_count() or 2))
        self.assertEqual(options.inter_op_num_threads, 1)


# --------------------------------------------------------------------------
# The CLIP tokenizer's unknown-piece fallback
# --------------------------------------------------------------------------


class ClipTokenizerTest(unittest.TestCase):
    """A piece missing from the vocab must not crash the encoder, and must not
    turn the end-of-word marker into four characters of text."""

    # Present in the vocab below, so a fallback that walks the marker apart
    # emits these ids instead of failing silently.
    MARKER_IDS = {"<": 10, "/": 11, "w": 12, ">": 13}

    def _tokenizer(self, merges=()):
        vocab = {"<|startoftext|>": 1, "<|endoftext|>": 2, "a": 20, "b": 21}
        vocab.update(self.MARKER_IDS)
        directory = Path(self._tempdir())
        vocab_path = directory / "vocab.json"
        merges_path = directory / "merges.txt"
        vocab_path.write_text(json.dumps(vocab), encoding="utf-8")
        merges_path.write_text("#version: 0.2\n" + "".join(f"{a} {b}\n" for a, b in merges),
                               encoding="utf-8")
        return CLIP.Tokenizer(str(vocab_path), str(merges_path))

    def _tempdir(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        return tmp.name

    def test_a_remapped_byte_is_re_encoded_not_indexed_by_ord(self):
        tokenizer = self._tokenizer()
        # U+4E2D is three UTF-8 bytes, and 173 has no entry in bytes_to_unicode,
        # so it is remapped to a code point >= 256 and the piece built from it is
        # absent from the vocab.
        word = "".join(tokenizer.byte_encoder[b] for b in "\u4e2d".encode("utf-8"))
        self.assertTrue(any(ord(ch) >= 256 for ch in word),
                        "the fixture does not exercise a remapped byte")
        # The old fallback raised KeyError here.
        self.assertEqual(tokenizer.encode("\u4e2d"), [tokenizer.bos, tokenizer.eos])

    def test_end_of_word_is_not_split_into_its_characters(self):
        tokenizer = self._tokenizer(merges=[("a", "b" + CLIP.Tokenizer.END_OF_WORD)])
        # The merge produces "ab</w>", which the vocab above does not contain, so
        # the fallback runs on a piece carrying the end-of-word marker.
        ids = tokenizer.encode("ab")
        self.assertEqual(ids, [tokenizer.bos, 20, 21, tokenizer.eos])
        for marker in self.MARKER_IDS.values():
            self.assertNotIn(marker, ids)


# --------------------------------------------------------------------------
# The claim loop: a clip job with no asset id must still finish
# --------------------------------------------------------------------------


class _JobLoopHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _reply(self, status, payload, content_type="application/json"):
        body = payload if isinstance(payload, bytes) else json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self.server.requests.append(("GET", self.path))
        self._reply(200, b"\xff\xd8\xff\xe0", content_type="image/jpeg")

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(length)
        self.server.requests.append(("POST", self.path))
        if self.path.endswith("/claim"):
            self._reply(200, {"jobs": self.server.jobs})
        else:
            self._reply(200, {})


class _JobLoopServer(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, jobs):
        super().__init__(("127.0.0.1", 0), _JobLoopHandler)
        self.jobs = jobs
        self.requests = []

    @property
    def base(self):
        return f"http://127.0.0.1:{self.server_address[1]}"


class _StubEncoders:
    """Stands in for the ONNX session: a fixed vector, no numpy in the loop."""

    def __init__(self, *args, **kwargs):
        self.args = args
        self.kwargs = kwargs

    def image_embedding(self, image_bytes):
        return [0.5] * 4

    def text_embedding(self, query):
        return [0.25] * 4


class ClipJobLoopTest(unittest.TestCase):
    def test_a_clip_job_with_an_empty_asset_id_finishes(self):
        jobs = [{"id": "job-1", "type": "clip", "assetId": "", "claimToken": "tok"}]
        server = _JobLoopServer(jobs)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)

        directory = Path(tempfile.mkdtemp())
        self.addCleanup(lambda: directory.exists() and None)
        model = directory / "visual.onnx"
        model.write_bytes(b"not a real onnx model")

        env = {"STAINICH_KEY": "test-key", "STAINICH_KEY_FILE": ""}
        with mock.patch.dict(os.environ, env), mock.patch.object(CLIP, "Encoders", _StubEncoders):
            code = CLIP.main(["--url", server.base, "--types", "clip", "--once",
                              "--image-model", str(model), "--worker-id", "loop-test"])

        self.assertEqual(code, 0)
        posts = [path for method, path in server.requests if method == "POST"]
        # The run of the loop is the assertion: an uninitialized `query` raised
        # NameError after the result had been posted, and the handler for that
        # reported the finished job as failed.
        self.assertIn("/api/jobs/job-1/result", posts)
        self.assertNotIn("/api/jobs/job-1/fail", posts)


# --------------------------------------------------------------------------
# Every worker script still compiles on its own
# --------------------------------------------------------------------------


class CompileTest(unittest.TestCase):
    def test_every_worker_compiles(self):
        for name in ("clip", "face", "ocr"):
            with self.subTest(worker=name):
                result = subprocess.run(
                    [sys.executable, "-m", "py_compile", str(WORKERS / name / "worker.py")],
                    capture_output=True, text=True,
                )
                self.assertEqual(result.returncode, 0, result.stderr or result.stdout)


if __name__ == "__main__":
    unittest.main()
