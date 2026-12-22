#!/usr/bin/env bash
#
# verify-all-live.sh - the whole feature surface of a running server, live.
#
# smoke-live.sh answers one question: does the upload path a phone walks still
# work. This script answers the other one: does every feature family the server
# advertises actually behave, against a deployed binary, over the real network,
# with the real edge in front of it. It is deliberately strict - a wrong status,
# a missing field, a leaked field, a breached latency budget or a non-206 range
# response is a failure - because each of those is a bug a client would hit.
#
# The script reads nothing about the deployment from this file. The base URL, the
# scratch account and every secret arrive through the environment, and no secret
# is ever printed: passwords, PINs, API key secrets, session tokens and cookie
# values stay in this process. Requests name themselves like the mobile client
# does, because the edge rejects the default tooling User-Agent.
#
# Read-only latency checks against a large existing library are opt-in, through
# STAINICH_ADMIN_KEY_FILE. Without it, family 6 is skipped and nothing else
# changes. Those checks only ever issue GETs.
#
# Environment:
#   STAINICH_URL              required  base URL of the server to test
#   STAINICH_TEST_EMAIL       required  a dedicated, non-admin scratch account
#   STAINICH_TEST_PASS        required  its password, or ...
#   STAINICH_TEST_PASS_FILE   required  a file (mode 0600) holding the password
#   STAINICH_ADMIN_KEY_FILE   optional  file holding a read-only library API key
#   STAINICH_BURST            optional  parallel uploads in the burst (default 4)
#   STAINICH_MAX_UPLOAD_SEC   optional  per-upload latency budget (default 5)
#
# Exit status: 0 when every check passed, 1 on any failure, 2 when the
# environment is incomplete. Everything the run creates is removed in a finally
# block, so even a failing run leaves the server as it found it.

set -euo pipefail

die() {
	printf 'verify-all-live: %s\n' "$*" >&2
	exit 2
}

[ -n "${STAINICH_URL:-}" ] || die "STAINICH_URL is required"
[ -n "${STAINICH_TEST_EMAIL:-}" ] || die "STAINICH_TEST_EMAIL is required"
if [ -z "${STAINICH_TEST_PASS:-}" ]; then
	[ -n "${STAINICH_TEST_PASS_FILE:-}" ] || die "set STAINICH_TEST_PASS or STAINICH_TEST_PASS_FILE"
	[ -r "${STAINICH_TEST_PASS_FILE}" ] || die "STAINICH_TEST_PASS_FILE is not readable"
fi
if [ -n "${STAINICH_ADMIN_KEY_FILE:-}" ]; then
	[ -r "${STAINICH_ADMIN_KEY_FILE}" ] || die "STAINICH_ADMIN_KEY_FILE is not readable"
fi
command -v python3 >/dev/null 2>&1 || die "python3 is required"

export STAINICH_URL="${STAINICH_URL%/}"

exec python3 - <<'PY'
import base64
import hashlib
import http.client
import io
import json
import os
import random
import re
import secrets
import ssl
import sys
import threading
import time
import urllib.parse
import zipfile

BASE = os.environ["STAINICH_URL"]
EMAIL = os.environ["STAINICH_TEST_EMAIL"]
BURST = max(1, int(os.environ.get("STAINICH_BURST") or 4))
MAX_UPLOAD = float(os.environ.get("STAINICH_MAX_UPLOAD_SEC") or 5)


def read_secret(env_name, file_env_name):
    """Read a secret from the environment or a file, and never echo it."""
    if env_name and os.environ.get(env_name):
        return os.environ[env_name]
    path = os.environ.get(file_env_name)
    if not path:
        return ""
    with open(path, "r", encoding="utf-8") as handle:
        return handle.read().strip()


PASSWORD = read_secret("STAINICH_TEST_PASS", "STAINICH_TEST_PASS_FILE")
ADMIN_KEY = read_secret("", "STAINICH_ADMIN_KEY_FILE")
if not PASSWORD:
    print("verify-all-live: the scratch password is empty", file=sys.stderr)
    sys.exit(2)

PARSED = urllib.parse.urlsplit(BASE)
SECURE = PARSED.scheme == "https"
HOST = PARSED.hostname
ORIGIN = "%s://%s" % (PARSED.scheme, PARSED.netloc)

# The edge in front of the server answers 1010 to a request whose User-Agent is
# the Python default, so every request identifies itself the way the mobile
# client does. Origin is part of the same contract: the API is same-origin only.
USER_AGENT = (
    "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36"
)

# Immich v4.0.1 sync entity types: the whole set a client asks for after an
# install. The stream is expected to answer every one of them.
SYNC_TYPES = [
    "PendingResetV1",
    "AuthUsersV1", "AuthUsersV2", "UsersV1", "PartnersV1",
    "AssetsV1", "AssetsV2", "StacksV1",
    "PartnerAssetsV1", "PartnerAssetsV2", "PartnerStacksV1",
    "AlbumAssetsV1", "AlbumAssetsV2", "AlbumsV1", "AlbumsV2", "AlbumsV3",
    "AlbumUsersV1", "AlbumToAssetsV1", "AssetExifsV1", "AlbumAssetExifsV1",
    "AssetOcrV1", "PartnerAssetExifsV1",
    "MemoriesV1", "MemoriesV2", "MemoryToAssetsV1", "MemoryToAssetsV2",
    "PeopleV1", "AssetFacesV1", "AssetFacesV2", "AssetFacesV3",
    "UserMetadataV1", "AssetMetadataV1", "AssetEditsV1",
]

# A tiny valid baseline JPEG. Every upload appends a COM segment carrying a
# random payload, which keeps the bytes valid, makes their SHA-1 unique so the
# server never answers "duplicate" to a fresh upload, and changes the length so
# a range read is a real read.
JPEG_B64 = (
    "/9j/2wCEAAUDBAQEAwUEBAQFBQUGBwwIBwcHBw8LCwkMEQ8SEhEPERETFhwXExQaFRERGCEYGh0dHx8fExciJCIeJBweHx4BBQUFBwYHDggIDh4UERQeHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHv/AABEIADAAQAMBIgACEQEDEQH/xAGiAAABBQEBAQEBAQAAAAAAAAAAAQIDBAUGBwgJCgsQAAIBAwMCBAMFBQQEAAABfQECAwAEEQUSITFBBhNRYQcicRQygZGhCCNCscEVUtHwJDNicoIJChYXGBkaJSYnKCkqNDU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6g4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2drh4uPk5ebn6Onq8fLz9PX29/j5+gEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoLEQACAQIEBAMEBwUEBAABAncAAQIDEQQFITEGEkFRB2FxEyIygQgUQpGhscEJIzNS8BVictEKFiQ04SXxFxgZGiYnKCkqNTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqCg4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2dri4+Tl5ufo6ery8/T19vf4+fr/2gAMAwEAAhEDEQA/APmGCy6cVfgsvataCy9q0ILLpxX6XVxh5uAx+2pkQWXTir8Fl7VrwWXtV+Cy6cV51XGH2eAx+2pkwWXtV+Cy6cVrQWXTitCCy9q82rjD7TAY/bUyYLL2q/BZdOK1oLLpxV+Cy9q86rjD7PAY/bU86gsunFX4LL2rWgsvatCCy6cV01cYfxhgMfsZEFl04rQgsvataCy9qvwWXTivOq4w+zwGP2MmCy9qvwWXTiteCy6cVfgsvavOq4w+zwGP2MmCy9qvwWXTitaCy6cVoQWXtXm1cYfZ4DH7HnMFl04q/BZe1a8Fl7VfgsunFdVXGH8YYDH7amTBZdOKvwWXtWtBZe1aEFl04rzquMPs8Bj9tTIgsvar8Fl04rXgsvar8Fl7V5tXGH2eAx+2pkwWXtV+Cy6cVrQWXTitCCy9q86rjD7TAY/bU//Z"
)

GPS_LAT = 48.8566
GPS_LON = 2.3522


def unique_jpeg(tag):
    """One valid JPEG whose bytes no earlier run has produced."""
    payload = ("verify-all-live %s %s" % (tag, secrets.token_hex(12))).encode()
    segment = b"\xff\xfe" + (len(payload) + 2).to_bytes(2, "big") + payload
    raw = base64.b64decode(JPEG_B64)
    return raw[:2] + segment + raw[2:]


def sha1_hex(data):
    return hashlib.sha1(data).hexdigest()


class Reply:
    def __init__(self, status, body, headers, seconds, error=None):
        self.status = status
        self.body = body
        self.headers = headers or {}
        self.seconds = seconds
        self.error = error

    def json(self):
        try:
            return json.loads(self.body.decode("utf-8"))
        except Exception:
            return {}

    def header(self, name):
        return " ".join(self.headers.get(name.lower(), []))

    def cookies(self):
        """Every Set-Cookie value, kept apart so each one can be checked. The
        values themselves are credentials and are never printed."""
        return self.headers.get("set-cookie", [])

    def text(self, limit=90):
        return self.body[:limit].decode("utf-8", "replace").replace("\n", " ")


def connect(timeout):
    if SECURE:
        return http.client.HTTPSConnection(
            HOST, PARSED.port or 443, timeout=timeout,
            context=ssl.create_default_context())
    return http.client.HTTPConnection(HOST, PARSED.port or 80, timeout=timeout)


def call(method, path, body=None, headers=None, token=None, admin=False,
         timeout=60, origin=None, api_key=None, send_origin=True):
    """One request, measured from connect to the response headers."""
    started = time.monotonic()
    connection = None
    try:
        wanted = {
            "User-Agent": USER_AGENT,
            "Accept": "application/json",
        }
        if send_origin:
            wanted["Origin"] = ORIGIN if origin is None else origin
            wanted["Referer"] = BASE + "/"
        if token:
            wanted["Authorization"] = "Bearer " + token
        if api_key:
            wanted["x-api-key"] = api_key
        if admin and ADMIN_KEY:
            wanted["x-api-key"] = ADMIN_KEY
        if headers:
            wanted.update(headers)
        connection = connect(timeout)
        connection.request(method, path, body=body, headers=wanted)
        response = connection.getresponse()
        raw = response.read()
        seconds = time.monotonic() - started
        collected = {}
        for name, value in response.getheaders():
            # A response carries several Set-Cookie lines and a dict keyed by
            # name would silently keep only the last one, which is how a cookie
            # that is missing HttpOnly hides behind one that has it.
            collected.setdefault(name.lower(), []).append(value)
        return Reply(response.status, raw, collected, seconds)
    except Exception as err:  # a transport failure is a failed check, not a crash
        # Exception text can contain a request URL with share keys or passwords.
        return Reply(0, b"", {}, time.monotonic() - started,
                     type(err).__name__)
    finally:
        if connection is not None:
            connection.close()


def json_call(method, path, payload=None, token=None, headers=None, timeout=60, **kw):
    body = None
    wanted = dict(headers or {})
    if payload is not None:
        body = json.dumps(payload).encode()
        wanted["Content-Type"] = "application/json"
    return call(method, path, body=body, headers=wanted, token=token, timeout=timeout, **kw)


def multipart(fields, filename, data, mime="image/jpeg"):
    boundary = "----verifyalllive" + secrets.token_hex(12)
    out = []
    for name, value in fields.items():
        out.append(("--%s\r\n" % boundary).encode())
        out.append(('Content-Disposition: form-data; name="%s"\r\n\r\n' % name).encode())
        out.append(("%s\r\n" % value).encode())
    out.append(("--%s\r\n" % boundary).encode())
    out.append(('Content-Disposition: form-data; name="assetData"; filename="%s"\r\n' % filename).encode())
    out.append(("Content-Type: %s\r\n\r\n" % mime).encode())
    out.append(data)
    out.append(("\r\n--%s--\r\n" % boundary).encode())
    return b"".join(out), "multipart/form-data; boundary=%s" % boundary


def multipart_file(field, filename, data, mime=None):
    """One file part and nothing else, which is what an avatar upload is."""
    boundary = "----verifyalllive" + secrets.token_hex(12)
    out = [("--%s\r\n" % boundary).encode(),
           ('Content-Disposition: form-data; name="%s"; filename="%s"\r\n'
            % (field, filename)).encode()]
    if mime:
        out.append(("Content-Type: %s\r\n" % mime).encode())
    out.append(b"\r\n")
    out.append(data)
    out.append(("\r\n--%s--\r\n" % boundary).encode())
    return b"".join(out), "multipart/form-data; boundary=%s" % boundary


def post_avatar(token, filename, data, mime=None):
    payload, content_type = multipart_file("file", filename, data, mime)
    return call("POST", "/api/users/profile-image", body=payload,
                headers={"Content-Type": content_type}, token=token, timeout=60)


def synthetic_heic():
    """The bytes a phone's selfie starts with: an ftyp box naming heic, then mdat.

    The server never decodes an avatar, so a real header is what makes this an
    honest test of the sniffer rather than of a decoder.
    """
    payload = b"heic" + b"\x00\x00\x00\x00" + b"mif1" + b"heic"
    header = (8 + len(payload)).to_bytes(4, "big") + b"ftyp" + payload
    mdat = (8 + 32).to_bytes(4, "big") + b"mdat" + secrets.token_bytes(32)
    return header + mdat


def post_asset(token, name, fields, data, timeout=None, checksum=None, extra=None):
    payload, content_type = multipart(fields, name, data)
    headers = {"Content-Type": content_type}
    headers.update(extra or {})
    if checksum:
        headers["x-immich-checksum"] = checksum
    return call("POST", "/api/assets", body=payload, headers=headers,
                token=token, timeout=timeout or (MAX_UPLOAD + 25))


# ---------------------------------------------------------------------------
# Recording
# ---------------------------------------------------------------------------

STATE = {
    "rows": [],
    "failures": 0,
    "token": None,
    "user_id": None,
    "admin_ok": False,
}
CREATED = {
    "assets": [],       # every uploaded asset id, hard-deleted in cleanup
    "albums": [],
    "shared_links": [],
    "tags": [],
    "stacks": [],
    "memories": [],
    "people": [],
    "activities": [],
    "api_keys": [],
    "sessions": [],
    "profile_image": False,  # a scratch avatar is set, so cleanup must remove it
}


def check(name, ok, status, seconds, detail=""):
    STATE["rows"].append((name, status, seconds, detail, bool(ok)))
    if not ok:
        STATE["failures"] += 1
    print("  %-6s %-58s %-5s %8.1f ms  %s" % (
        "ok" if ok else "FAIL", name, status, seconds * 1000.0, detail), flush=True)
    return ok


def expect_status(name, reply, wanted, detail=""):
    """Record one status assertion. wanted may be an int or a tuple."""
    if isinstance(wanted, (tuple, list)):
        ok = reply.status in wanted
    else:
        ok = reply.status == wanted
    note = detail
    if not ok:
        # Authentication, API-key and auth-code responses can contain credentials.
        # Never include a response body in failure output, even for other checks.
        note = reply.error or note or "unexpected status"
    return check(name, ok, reply.status, reply.seconds, note)


def section(title):
    print("", flush=True)
    print("== %s ==" % title, flush=True)


# ---------------------------------------------------------------------------
# Family 1: discovery, server, CORS, embedded web UI
# ---------------------------------------------------------------------------

def family_discovery():
    section("1. discovery, server, CORS, embedded web UI")

    reply = call("GET", "/.well-known/immich", timeout=20)
    body = reply.json()
    api = body.get("api") if isinstance(body, dict) else None
    endpoint = (api or {}).get("endpoint")
    expect_status("GET /.well-known/immich", reply, 200,
                  "api.endpoint=%s" % endpoint)
    check("well-known advertises api.endpoint == /api", endpoint == "/api", 200,
          reply.seconds, "endpoint=%s" % endpoint)

    reply = call("GET", "/api/server/ping", timeout=15)
    ping = reply.json() if isinstance(reply.json(), dict) else {}
    expect_status("GET /api/server/ping", reply, 200, "res=%s" % ping.get("res"))
    check("GET /api/server/ping res is pong", ping.get("res") == "pong",
          reply.status, reply.seconds, "res=%s" % ping.get("res"))

    # Phase 6 self-hoster surface: unauthenticated health probes and the
    # gated metrics endpoint. /health and /healthz must answer 200 with
    # status=="ok" and db=="ok"; /metrics must 404 for anyone unauthenticated
    # so a public tunnel never leaks runtime metrics.
    for path in ("/health", "/healthz"):
        reply = call("GET", path, timeout=15)
        body = reply.json() if isinstance(reply.json(), dict) else {}
        expect_status("GET %s" % path, reply, 200,
                      "status=%s db=%s" % (body.get("status"), body.get("db")))
        check("GET %s reports status=ok db=ok" % path,
              reply.status == 200 and body.get("status") == "ok"
              and body.get("db") == "ok",
              reply.status, reply.seconds,
              "status=%s db=%s" % (body.get("status"), body.get("db")))

    reply = call("GET", "/metrics", timeout=15)
    check("GET /metrics unauthenticated is 404 (no tunnel leak)",
          reply.status == 404, reply.status, reply.seconds,
          "refused" if reply.status == 404 else "LEAKED status=%d" % reply.status)

    # PWA manifest and icon: the embedded web UI must be installable.
    reply = call("GET", "/manifest.webmanifest", timeout=15)
    manifest = reply.json() if isinstance(reply.json(), dict) else {}
    ct = reply.header("content-type")
    check("GET /manifest.webmanifest is application/manifest+json",
          reply.status == 200 and "application/manifest+json" in ct,
          reply.status, reply.seconds, "content-type=%s" % (ct or "absent"))
    check("GET /manifest.webmanifest name=Stainich display=standalone",
          reply.status == 200 and manifest.get("name") == "Stainich"
          and manifest.get("display") == "standalone",
          reply.status, reply.seconds,
          "name=%s display=%s" % (manifest.get("name"), manifest.get("display")))

    reply = call("GET", "/icon.svg", timeout=15)
    ct = reply.header("content-type")
    check("GET /icon.svg is image/svg+xml with <svg",
          reply.status == 200 and "image/svg+xml" in ct
          and b"<svg" in reply.body,
          reply.status, reply.seconds,
          "content-type=%s, %d bytes" % (ct or "absent", len(reply.body)))

    reply = call("GET", "/api/server/version", timeout=15)
    payload = reply.json() if isinstance(reply.json(), dict) else {}
    level = payload.get("featureLevel")
    expect_status("GET /api/server/version", reply, 200, "featureLevel=%s" % level)
    version_ok = (payload.get("major") == 4 and payload.get("minor") == 0
                  and payload.get("patch") == 1 and level == 4)
    check("GET /api/server/version is 4.0.1 with featureLevel 4", version_ok,
          reply.status, reply.seconds,
          "major=%s minor=%s patch=%s featureLevel=%s" % (
              payload.get("major"), payload.get("minor"), payload.get("patch"), level))

    reply = call("GET", "/api/server/about", timeout=15)
    about = reply.json() if isinstance(reply.json(), dict) else {}
    runtime = str(about.get("nodejs") or "")
    expect_status("GET /api/server/about", reply, 200, "runtime=%s" % runtime)
    check("GET /api/server/about reports a go1.25 runtime",
          "go1.25" in runtime, reply.status, reply.seconds, "runtime=%s" % runtime)
    check("GET /api/server/about is not the old go1.22.2 build",
          "go1.22.2" not in runtime, reply.status, reply.seconds,
          "runtime=%s" % runtime)

    for path in ("/api/server/features", "/api/server/config", "/api/server/theme",
                 "/api/server/media-types", "/api/public/config"):
        reply = call("GET", path, timeout=20)
        expect_status("GET %s" % path, reply, 200, "%d bytes" % len(reply.body))

    # CORS: a foreign origin must not be reflected, the server's own origin must
    # be echoed exactly. Reflecting the foreign one would let any page read an
    # authenticated response with the visitor's cookies.
    reply = call("GET", "/api/server/ping", origin="https://evil.example", timeout=15)
    allowed = reply.header("access-control-allow-origin")
    check("CORS does not reflect https://evil.example", allowed == "", reply.status,
          reply.seconds, "allow-origin=%s" % (allowed or "absent"))

    reply = call("GET", "/api/server/ping", origin=ORIGIN, timeout=15)
    allowed = reply.header("access-control-allow-origin")
    check("CORS echoes the server's own origin", allowed == ORIGIN, reply.status,
          reply.seconds, "allow-origin=%s" % allowed)

    # The SPA has to answer every client route the app can deep-link into.
    for route in ["/", "/login", "/memories", "/archive", "/albums", "/people",
                  "/search", "/trash", "/admin", "/share/test-key"]:
        reply = call("GET", route, timeout=20, headers={"Accept": "text/html"})
        text = reply.body.decode("utf-8", "replace")
        ok = (reply.status == 200 and 'data-cfasync="false"' in text
              and "<html" in text.lower())
        check("SPA route %s" % route, ok, reply.status, reply.seconds,
              "%d byte HTML%s" % (len(reply.body),
                                  "" if 'data-cfasync' in text else ", no cfasync"))

    # app.js is served pre-compressed and revalidates with an ETag.
    reply = call("GET", "/app.js", timeout=30, headers={
        "Accept-Encoding": "gzip", "Accept": "*/*"})
    gzipped = reply.header("content-encoding")
    size = len(reply.body)
    ok = (reply.status == 200 and "gzip" in gzipped.lower()
          and 0 < size < 45 * 1024)
    check("GET /app.js gzipped < 45 KiB", ok, reply.status, reply.seconds,
          "%d bytes, encoding=%s" % (size, gzipped or "identity"))

    etag = reply.header("etag")
    if etag:
        again = call("GET", "/app.js", timeout=30, headers={
            "Accept-Encoding": "gzip", "Accept": "*/*", "If-None-Match": etag})
        check("GET /app.js revalidates with 304", again.status == 304,
              again.status, again.seconds, "If-None-Match honoured")
    else:
        check("GET /app.js revalidates with 304", False, reply.status,
              reply.seconds, "no ETag on the asset")


# ---------------------------------------------------------------------------
# Family 2: auth, sessions, API keys, passkeys, locked-folder isolation
# ---------------------------------------------------------------------------

def family_auth():
    section("2. auth, sessions, API keys, passkeys, locked-folder isolation")

    reply = json_call("POST", "/api/auth/login",
                      {"email": EMAIL, "password": PASSWORD}, timeout=30)
    body = reply.json() if isinstance(reply.json(), dict) else {}
    token = body.get("accessToken") or body.get("access_token") or ""
    STATE["token"] = token
    expect_status("POST /api/auth/login", reply, (200, 201),
                  "session opened" if token else "no access token")
    if not token:
        return False

    # The session credential is the access-token cookie, and it is the one that
    # must be HttpOnly. The two companion cookies the web client reads carry the
    # auth type and a flag, and are deliberately readable, so asserting HttpOnly
    # across all of them would be wrong. Values are never printed.
    cookies = reply.cookies()
    access = next((item for item in cookies
                   if item.lower().startswith("immich_access_token=")), "")
    access_lower = access.lower()
    has_http_only = "httponly" in access_lower
    has_samesite = "samesite" in access_lower
    has_secure = "secure" in access_lower
    check("login access-token cookie is HttpOnly; Secure; SameSite",
          bool(access) and has_http_only and has_samesite and has_secure,
          reply.status, reply.seconds,
          "%d cookies, access-token HttpOnly=%s Secure=%s SameSite=%s" % (
              len(cookies), has_http_only, has_secure, has_samesite))

    reply = json_call("POST", "/api/auth/validateToken", {}, token=token, timeout=20)
    expect_status("POST /api/auth/validateToken", reply, (200, 201),
                  "token accepted")

    # A non-admin scratch token must not open /metrics even when the
    # deployment enabled the local-scrape flag: only an admin or a direct
    # header-less loopback scrape passes.
    reply = call("GET", "/metrics", token=token, timeout=15)
    check("GET /metrics with scratch non-admin token is 404",
          reply.status == 404, reply.status, reply.seconds,
          "refused" if reply.status == 404 else "LEAKED status=%d" % reply.status)

    reply = call("GET", "/api/users/me", token=token, timeout=20)
    me = reply.json() if isinstance(reply.json(), dict) else {}
    STATE["user_id"] = me.get("id") or ""
    expect_status("GET /api/users/me", reply, 200,
                  "id=%s" % str(me.get("id"))[:8])

    reply = json_call("PATCH", "/api/users/me", {"name": me.get("name") or ""},
                      token=token, timeout=20)
    expect_status("PATCH /api/users/me (v3.4.2 alias)", reply, 200,
                  "profile patch accepted")

    reply = json_call("PATCH", "/api/users/me/preferences",
                      {"folders": {"enabled": False}}, token=token, timeout=20)
    expect_status("PATCH /api/users/me/preferences (v3.4.2 alias)", reply, 200,
                  "preferences patch accepted")

    # A child session: created, then deleted.
    reply = json_call("POST", "/api/sessions",
                      {"deviceType": "verify-all-live", "deviceOS": "linux"},
                      token=token, timeout=20)
    session = reply.json() if isinstance(reply.json(), dict) else {}
    session_id = session.get("id") or ""
    expect_status("POST /api/sessions (child session)", reply, 201,
                  "id=%s" % str(session_id)[:8])
    if session_id:
        reply = call("DELETE", "/api/sessions/%s" % session_id, token=token, timeout=20)
        expect_status("DELETE /api/sessions/{id}", reply, 204, "child session closed")

    # API key lifecycle, including the rotation that must invalidate the old one.
    reply = json_call("POST", "/api/api-keys",
                      {"name": "verify-all-live", "permissions": ["all"]},
                      token=token, timeout=20)
    key = reply.json() if isinstance(reply.json(), dict) else {}
    key_id = key.get("id") or ""
    key_secret = key.get("secret") or ""
    if key_id:
        CREATED["api_keys"].append(key_id)
    expect_status("POST /api/api-keys", reply, 201,
                  "id=%s, secret issued" % str(key_id)[:8])

    if key_secret:
        reply = call("GET", "/api/users/me", api_key=key_secret, timeout=20)
        expect_status("GET /api/users/me with the new API key", reply, 200,
                      "key authenticates")
    else:
        check("GET /api/users/me with the new API key", False, 0, 0.0,
              "no secret returned")

    rotated = ""
    if key_id:
        reply = json_call("POST", "/api/api-keys/%s/rotate" % key_id, {},
                          token=token, timeout=20)
        rotated = (reply.json() if isinstance(reply.json(), dict) else {}).get("secret") or ""
        expect_status("POST /api/api-keys/{id}/rotate", reply, 200,
                      "fresh secret issued")

    if rotated and key_secret:
        reply = call("GET", "/api/users/me", api_key=key_secret, timeout=20)
        check("old API key is rejected after rotation", reply.status == 401,
              reply.status, reply.seconds, "old secret -> %d" % reply.status)
        reply = call("GET", "/api/users/me", api_key=rotated, timeout=20)
        check("new API key authenticates after rotation", reply.status == 200,
              reply.status, reply.seconds, "new secret -> %d" % reply.status)

    if key_id:
        reply = call("DELETE", "/api/api-keys/%s" % key_id, token=token, timeout=20)
        expect_status("DELETE /api/api-keys/{id}", reply, 204, "key removed")
        if reply.status == 204 and key_id in CREATED["api_keys"]:
            CREATED["api_keys"].remove(key_id)

    # Passkeys: the ceremony has to start against the server's own host name.
    reply = call("GET", "/api/passkeys", token=token, timeout=20)
    registered = reply.json() if isinstance(reply.json(), list) else []
    expect_status("GET /api/passkeys", reply, 200, "%d registered" % len(registered))

    reply = json_call("POST", "/api/passkeys/registration/start", {},
                      token=token, timeout=20)
    registration = reply.json() if isinstance(reply.json(), dict) else {}
    challenge = registration.get("challenge") or ""
    rp_id = ((registration.get("rp") or {}).get("id")) or ""
    expect_status("POST /api/passkeys/registration/start", reply, 200,
                  "challenge issued" if challenge else "no challenge")
    check("passkey registration binds the server host",
          bool(challenge) and (rp_id == HOST or rp_id.endswith("." + HOST)
                               or HOST.endswith("." + rp_id)),
          reply.status, reply.seconds, "rp.id=%s" % rp_id)

    reply = json_call("POST", "/api/passkeys/authentication/start", {},
                      token=token, timeout=20)
    auth_challenge = (reply.json() if isinstance(reply.json(), dict) else {}).get("challenge")
    expect_status("POST /api/passkeys/authentication/start", reply, 200,
                  "challenge issued" if auth_challenge else "no challenge")

    return locked_folder_isolation(token)


def locked_folder_isolation(token):
    """The privacy checks: a locked asset must vanish from every public surface."""
    section("2b. locked-folder privacy isolation")

    # EXIF GPS is written through PATCH rather than a hand-built APP1 block: it
    # exercises the EXIF-edit path at the same time as it puts the asset on the
    # map, which is what the isolation checks need.
    data = unique_jpeg("locked")
    stamp = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())
    device = "verify-all-live-" + secrets.token_hex(4)
    reply = post_asset(token, "verify-locked.jpg", {
        "deviceAssetId": device + "-locked",
        "deviceId": device,
        "fileCreatedAt": stamp,
        "fileModifiedAt": stamp,
    }, data)
    body = reply.json() if isinstance(reply.json(), dict) else {}
    asset_id = body.get("id") or ""
    if asset_id:
        CREATED["assets"].append(asset_id)
    expect_status("POST /api/assets (locked-folder fixture)", reply, 201,
                  "id=%s" % asset_id[:8])
    if not asset_id:
        return False

    reply = json_call("PATCH", "/api/assets/%s" % asset_id,
                      {"latitude": GPS_LAT, "longitude": GPS_LON},
                      token=token, timeout=25)
    patched = reply.json() if isinstance(reply.json(), dict) else {}
    exif = (patched.get("exifInfo") or {}) if isinstance(patched, dict) else {}
    got_lat = exif.get("latitude")
    check("PATCH /api/assets/{id} writes EXIF GPS",
          reply.status == 200 and got_lat is not None
          and abs(float(got_lat) - GPS_LAT) < 0.001, reply.status, reply.seconds,
          "latitude=%s" % got_lat)

    # The asset must be on the map while it is unlocked, or the isolation checks
    # below would pass for the wrong reason.
    reply = call("GET", "/api/map/markers", token=token, timeout=30)
    markers = reply.json() if isinstance(reply.json(), list) else []
    on_map = any(isinstance(m, dict) and m.get("id") == asset_id for m in markers)
    check("GET /api/map/markers shows the unlocked asset", on_map,
          reply.status, reply.seconds, "%d markers" % len(markers))

    # An album holding it, plus a temporary PIN, plus the lock itself.
    reply = json_call("POST", "/api/albums",
                      {"albumName": "verify-all-live locked", "assetIds": [asset_id]},
                      token=token, timeout=25)
    album = reply.json() if isinstance(reply.json(), dict) else {}
    album_id = album.get("id") or ""
    if album_id:
        CREATED["albums"].append(album_id)
    expect_status("POST /api/albums (locked-folder fixture)", reply, (200, 201),
                  "id=%s" % album_id[:8])

    # Clear any PIN a previous run left behind before setting one: PinSetupDto
    # refuses an account that already has a PIN, and a run that died between
    # setting and clearing it must not poison the next one. The reset always
    # verifies the account password and is a no-op when no PIN is set.
    reply = json_call("DELETE", "/api/auth/pin-code", {"password": PASSWORD},
                      token=token, timeout=25)
    expect_status("DELETE /api/auth/pin-code (clean slate)", reply, (200, 204),
                  "no PIN before the lock test")

    pin = "%06d" % random.randint(0, 999999)
    reply = json_call("POST", "/api/auth/pin-code", {"pinCode": pin},
                      token=token, timeout=25)
    # PinSetupDto answers 204 with no body, like the rest of the auth writes.
    pin_set = reply.status in (200, 201, 204)
    expect_status("POST /api/auth/pin-code (temporary PIN)", reply, (200, 201, 204),
                  "6-digit PIN set" if pin_set else "PIN not set")

    # Baseline heatmap before the lock: the total must drop by exactly one once
    # the asset is locked, which proves the heatmap excludes locked assets.
    reply = call("GET", "/api/users/me/calendar-heatmap", token=token, timeout=30)
    heatmap = reply.json() if isinstance(reply.json(), dict) else {}
    before_sum = sum((row.get("count") or 0) for row in (heatmap.get("series") or [])
                     if isinstance(row, dict))

    reply = json_call("PATCH", "/api/assets/%s" % asset_id,
                      {"visibility": "locked"}, token=token, timeout=25)
    expect_status("PATCH /api/assets/{id} visibility=locked", reply, 200,
                  "asset locked")

    if pin_set:
        reply = json_call("POST", "/api/auth/session/lock", {}, token=token, timeout=20)
        expect_status("POST /api/auth/session/lock", reply, (200, 204),
                      "session locked")

    reply = call("GET", "/api/map/markers", token=token, timeout=30)
    markers = reply.json() if isinstance(reply.json(), list) else []
    leaked = any(isinstance(m, dict) and m.get("id") == asset_id for m in markers)
    check("GET /api/map/markers hides the locked asset", not leaked, reply.status,
          reply.seconds, "%d markers, locked asset %s" % (
              len(markers), "LEAKED" if leaked else "absent"))

    if album_id:
        reply = call("GET", "/api/albums/%s/map-markers" % album_id, token=token, timeout=30)
        markers = reply.json() if isinstance(reply.json(), list) else []
        leaked = any(isinstance(m, dict) and m.get("id") == asset_id for m in markers)
        check("GET /api/albums/{id}/map-markers hides it (P0-1)", not leaked,
              reply.status, reply.seconds, "%d markers, locked asset %s" % (
                  len(markers), "LEAKED" if leaked else "absent"))

        reply = call("GET", "/api/albums", token=token, timeout=30)
        albums = reply.json() if isinstance(reply.json(), list) else []
        record = next((a for a in albums
                       if isinstance(a, dict) and a.get("id") == album_id), {})
        count = record.get("assetCount")
        check("GET /api/albums assetCount excludes it (P1-12)", count == 0,
              reply.status, reply.seconds, "assetCount=%s" % count)

    reply = call("GET", "/api/users/me/calendar-heatmap", token=token, timeout=30)
    heatmap = reply.json() if isinstance(reply.json(), dict) else {}
    after_sum = sum((row.get("count") or 0) for row in (heatmap.get("series") or [])
                    if isinstance(row, dict))
    check("GET /api/users/me/calendar-heatmap excludes it (P1-13)",
          after_sum == before_sum - 1, reply.status, reply.seconds,
          "%d -> %d" % (before_sum, after_sum))

    reply = call("GET", "/api/timeline/buckets?visibility=locked", token=token, timeout=30)
    check("GET /api/timeline/buckets?visibility=locked is 403 while locked",
          reply.status == 403, reply.status, reply.seconds,
          "locked timeline refused")

    # Unlock and prove the locked view opens up again.
    if pin_set:
        reply = json_call("POST", "/api/auth/session/unlock", {"pinCode": pin},
                          token=token, timeout=25)
        # SessionUnlockDto answers 204, like the lock that precedes it.
        expect_status("POST /api/auth/session/unlock", reply, (200, 201, 204),
                      "session elevated")
        reply = call("GET", "/api/timeline/buckets?visibility=locked", token=token, timeout=30)
        check("GET /api/timeline/buckets?visibility=locked is 200 once unlocked",
              reply.status == 200, reply.status, reply.seconds,
              "locked timeline visible to an elevated session")

    reply = json_call("PATCH", "/api/assets/%s" % asset_id,
                      {"visibility": "timeline"}, token=token, timeout=25)
    expect_status("PATCH /api/assets/{id} visibility=timeline", reply, 200,
                  "asset returned to the timeline")

    if pin_set:
        # PinCodeResetDto always verifies the account password, so the reset
        # sends it: the PIN alone is not a verifier for its own removal.
        reply = json_call("DELETE", "/api/auth/pin-code",
                          {"password": PASSWORD}, token=token, timeout=25)
        removed = reply.status in (200, 204)
        expect_status("DELETE /api/auth/pin-code", reply, (200, 204),
                      "temporary PIN removed" if removed else "PIN still set")

    return True


# ---------------------------------------------------------------------------
# Family 3: upload, dedupe, burst, range, trash and restore
# ---------------------------------------------------------------------------

def family_upload(token):
    section("3. upload, deduplication, 4-way burst, range 206, trash and restore")

    stamp = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())
    device = "verify-all-live-" + secrets.token_hex(4)
    data = unique_jpeg("single")
    live_photo = "ffffffff-0000-4000-8000-" + secrets.token_hex(6)

    reply = post_asset(token, "verify-single.jpg", {
        "deviceAssetId": device + "-single",
        "deviceId": device,
        "fileCreatedAt": stamp,
        "fileModifiedAt": stamp,
        "livePhotoVideoId": live_photo,
    }, data)
    body = reply.json() if isinstance(reply.json(), dict) else {}
    asset_id = body.get("id") or ""
    if asset_id:
        CREATED["assets"].append(asset_id)
    check("POST /api/assets (single, < %.0fs)" % MAX_UPLOAD,
          reply.status == 201 and bool(asset_id) and reply.seconds < MAX_UPLOAD,
          reply.status, reply.seconds, "id=%s, %d bytes" % (asset_id[:8], len(data)))
    if not asset_id:
        return ""

    reply = call("GET", "/api/assets/%s" % asset_id, token=token, timeout=25)
    stored = reply.json() if isinstance(reply.json(), dict) else {}
    check("GET /api/assets/{id} reflects livePhotoVideoId",
          stored.get("livePhotoVideoId") == live_photo, reply.status,
          reply.seconds, "livePhotoVideoId=%s" % stored.get("livePhotoVideoId"))

    # The same bytes again: the checksum header has to short-circuit the decode.
    reply = post_asset(token, "verify-single.jpg", {
        "deviceAssetId": device + "-single-again",
        "deviceId": device,
        "fileCreatedAt": stamp,
        "fileModifiedAt": stamp,
    }, data, checksum=sha1_hex(data))
    dup = reply.json() if isinstance(reply.json(), dict) else {}
    check("re-upload with x-immich-checksum is a duplicate in < 1s",
          reply.status == 200 and dup.get("status") == "duplicate"
          and reply.seconds < 1.0, reply.status, reply.seconds,
          "status=%s, %.0f ms" % (dup.get("status"), reply.seconds * 1000.0))

    fresh = unique_jpeg("bulk-fresh")
    reply = json_call("POST", "/api/assets/bulk-upload-check", {
        "assets": [
            {"id": "existing", "checksum": sha1_hex(data)},
            {"id": "fresh", "checksum": sha1_hex(fresh)},
        ]}, token=token, timeout=25)
    payload = reply.json() if isinstance(reply.json(), dict) else {}
    results = payload.get("results") or []
    by_id = {item.get("id"): item for item in results if isinstance(item, dict)}
    existing = by_id.get("existing", {})
    new = by_id.get("fresh", {})
    expect_status("POST /api/assets/bulk-upload-check", reply, 200,
                  "existing=%s fresh=%s" % (existing.get("action"), new.get("action")))
    check("bulk-upload-check marks existing duplicate and fresh accept",
          existing.get("action") == "reject"
          and (existing.get("reason") == "duplicate"
               or existing.get("assetId") == asset_id)
          and new.get("action") == "accept", reply.status, reply.seconds,
          "existing=%s/%s fresh=%s" % (existing.get("action"),
                                       existing.get("reason"), new.get("action")))

    # The burst a phone's first batch looks like.
    outcomes = []
    guard = threading.Lock()

    def one(index):
        photo = unique_jpeg("burst-%d" % index)
        result = post_asset(token, "verify-burst-%d.jpg" % index, {
            "deviceAssetId": "%s-burst-%d" % (device, index),
            "deviceId": device,
            "fileCreatedAt": stamp,
            "fileModifiedAt": stamp,
        }, photo)
        parsed = result.json() if isinstance(result.json(), dict) else {}
        with guard:
            outcomes.append((result.status, result.seconds, parsed.get("id") or ""))

    threads = [threading.Thread(target=one, args=(index,)) for index in range(BURST)]
    started = time.monotonic()
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    wall = time.monotonic() - started
    created = 0
    for status, seconds, created_id in outcomes:
        if created_id:
            CREATED["assets"].append(created_id)
        if status == 201 and created_id:
            created += 1
    check("POST /api/assets burst x%d (%d/%d in < 6s)" % (BURST, BURST, BURST),
          created == BURST and wall < 6.0, 201, wall,
          "%d/%d created, wall %.0f ms" % (created, BURST, wall * 1000.0))

    # Both derivations: the tile the grid draws, and the bytes the phone asked
    # for. ?proxy=1 keeps the original on this origin so the bytes are ours.
    reply = call("GET", "/api/assets/%s/thumbnail" % asset_id, token=token, timeout=60)
    check("GET /api/assets/{id}/thumbnail is a JPEG",
          reply.status == 200 and reply.body[:2] == b"\xff\xd8" and len(reply.body) > 2,
          reply.status, reply.seconds, "%d byte JPEG" % len(reply.body))

    # ?size=original and ?size=fullsize are the "show me the real picture"
    # sizes. Both must answer with the uploaded file byte for byte - a 1440px
    # re-encode is both slower and worse - and both must be immutable because
    # the URL names one fixed asset id. ?proxy=1 keeps the bytes on this origin
    # so they can be hashed; without it the deployment's stream mode hands out
    # a signed URL to the storage host instead.
    wanted_sha = hashlib.sha256(data).hexdigest()
    for size in ("original", "fullsize"):
        reply = call("GET", "/api/assets/%s/thumbnail?size=%s&proxy=1"
                     % (asset_id, size), token=token, timeout=120)
        got_sha = hashlib.sha256(reply.body).hexdigest()
        exact = reply.status == 200 and got_sha == wanted_sha
        check("GET /api/assets/{id}/thumbnail?size=%s is the original's bytes" % size,
              exact, reply.status, reply.seconds,
              "sha256 %s" % ("matches the upload" if exact
                             else "MISMATCH (%d bytes)" % len(reply.body)))
        cache = reply.header("cache-control")
        check("GET /api/assets/{id}/thumbnail?size=%s is immutable" % size,
              cache == "private, max-age=31536000, immutable", reply.status,
              reply.seconds, "cache-control=%s" % (cache or "absent"))

    # The same URL without ?proxy= answers the way the deployment's stream mode
    # says: either the bytes on this origin, or a 302 to the signed storage URL
    # with no-store so a signed URL is never cached. Either is correct; a 500 or
    # a re-encode is not.
    reply = call("GET", "/api/assets/%s/thumbnail?size=original" % asset_id,
                 token=token, timeout=120)
    location = reply.header("location")
    if reply.status == 302:
        ok = bool(location) and reply.header("cache-control") == "no-store"
        detail = "signed URL handed out, cache-control=no-store"
    else:
        ok = (reply.status == 200
              and hashlib.sha256(reply.body).hexdigest() == wanted_sha)
        detail = "served on this origin, %d bytes" % len(reply.body)
    if not ok:
        detail = reply.error or reply.text(80) or detail
    check("GET /api/assets/{id}/thumbnail?size=original follows the stream mode",
          ok, reply.status, reply.seconds, detail)

    reply = call("GET", "/api/assets/%s/original?proxy=1" % asset_id, token=token, timeout=120)
    same = hashlib.sha256(reply.body).hexdigest() == hashlib.sha256(data).hexdigest()
    check("GET /api/assets/{id}/original is byte-identical",
          reply.status == 200 and same, reply.status, reply.seconds,
          "sha256 %s" % ("matches the upload" if same else "MISMATCH"))

    cache = reply.header("cache-control")
    check("GET /api/assets/{id}/original is immutable",
          cache == "private, max-age=31536000, immutable", reply.status,
          reply.seconds, "cache-control=%s" % (cache or "absent"))

    reply = call("GET", "/api/assets/%s/original?proxy=1" % asset_id,
                 headers={"Range": "bytes=0-63"}, token=token, timeout=120)
    ranged = (reply.status == 206 and len(reply.body) == 64
              and reply.body == data[:64])
    check("GET /api/assets/{id}/original Range: bytes=0-63 is 206",
          ranged, reply.status, reply.seconds,
          "%d bytes, %s" % (len(reply.body),
                            "matches the head of the upload" if ranged else "MISMATCH"))

    reply = json_call("PATCH", "/api/assets", {"ids": [asset_id], "isFavorite": True},
                      token=token, timeout=25)
    expect_status("PATCH /api/assets (bulk favorite)", reply, 200, "one id favorited")

    reply = json_call("PATCH", "/api/assets/%s" % asset_id, {"isFavorite": False},
                      token=token, timeout=25)
    expect_status("PATCH /api/assets/{id}", reply, 200, "favorite cleared")

    # Trash then restore: a soft delete must not remove the bytes, and restore
    # must bring the asset back into the timeline.
    reply = json_call("DELETE", "/api/assets", {"ids": [asset_id]}, token=token, timeout=30)
    expect_status("DELETE /api/assets (soft trash)", reply, 204, "asset trashed")

    reply = json_call("POST", "/api/trash/restore/assets", {"ids": [asset_id]},
                      token=token, timeout=30)
    expect_status("POST /api/trash/restore/assets", reply, (200, 201), "asset restored")

    reply = call("GET", "/api/assets/%s" % asset_id, token=token, timeout=25)
    restored = reply.json() if isinstance(reply.json(), dict) else {}
    check("restored asset reports isTrashed == false",
          restored.get("isTrashed") is False, reply.status, reply.seconds,
          "isTrashed=%s" % restored.get("isTrashed"))

    return asset_id


# ---------------------------------------------------------------------------
# Family 3b: the avatar a phone uploads and fetches back
# ---------------------------------------------------------------------------

def family_avatars(token):
    """A HEIC selfie is a legitimate avatar, and the cache policy has to know
    whether the URL names one image or "whatever is there now".

    The scratch account starts and ends with no avatar: the upload replaces the
    previous file, the delete removes the file and the path, and the finally
    block removes whatever a failed run left behind.
    """
    section("3b. avatar upload: JPEG and HEIC, cache policy, delete")

    uid = STATE.get("user_id") or ""
    if not uid:
        check("the avatar family needs the signed-in user id", False, "SKIP", 0.0,
              "/api/users/me carried no id")
        return

    CREATED["profile_image"] = True

    photo = unique_jpeg("avatar")
    reply = post_avatar(token, "verify-avatar.jpg", photo, "image/jpeg")
    created = reply.json() if isinstance(reply.json(), dict) else {}
    check("POST /api/users/profile-image (JPEG) is 201",
          reply.status == 201 and bool(created.get("profileImagePath")),
          reply.status, reply.seconds,
          "profileImagePath set" if created.get("profileImagePath")
          else (reply.error or reply.text(80)))

    reply = call("GET", "/api/users/%s/profile-image" % uid, token=token, timeout=60)
    same = hashlib.sha256(reply.body).hexdigest() == hashlib.sha256(photo).hexdigest()
    check("GET /api/users/{id}/profile-image is the uploaded JPEG",
          reply.status == 200 and same, reply.status, reply.seconds,
          "sha256 %s" % ("matches the upload" if same
                         else "MISMATCH (%d bytes)" % len(reply.body)))
    content_type = reply.header("content-type")
    check("JPEG avatar is served as image/jpeg",
          content_type.startswith("image/jpeg"), reply.status, reply.seconds,
          "content-type=%s" % (content_type or "absent"))
    cache = reply.header("cache-control")
    check("unversioned avatar is cached for a day, not a year",
          cache == "private, max-age=86400", reply.status, reply.seconds,
          "cache-control=%s" % (cache or "absent"))

    # A HEIC selfie is what a phone actually sends. It must replace the JPEG
    # rather than being refused as an unsupported type, and the type it comes
    # back as must be the type it is.
    heic = synthetic_heic()
    reply = post_avatar(token, "IMG_0001.HEIC", heic)
    replaced = reply.json() if isinstance(reply.json(), dict) else {}
    stored = str(replaced.get("profileImagePath") or "")
    check("POST /api/users/profile-image (HEIC) is 201 and replaces the JPEG",
          reply.status == 201 and stored.endswith(".heic"),
          reply.status, reply.seconds,
          "stored as .heic" if stored.endswith(".heic")
          else (reply.error or reply.text(80) or "stored as %s" % (stored or "nothing")))

    reply = call("GET", "/api/users/%s/profile-image" % uid, token=token, timeout=60)
    same = reply.body == heic
    check("GET /api/users/{id}/profile-image is the uploaded HEIC",
          reply.status == 200 and same, reply.status, reply.seconds,
          "%d bytes, %s" % (len(reply.body),
                            "matches the upload" if same else "MISMATCH"))
    content_type = reply.header("content-type")
    check("HEIC avatar is served as image/heic", content_type == "image/heic",
          reply.status, reply.seconds, "content-type=%s" % (content_type or "absent"))
    cache = reply.header("cache-control")
    check("unversioned HEIC avatar keeps the one-day window",
          cache == "private, max-age=86400", reply.status, reply.seconds,
          "cache-control=%s" % (cache or "absent"))

    reply = call("GET", "/api/users/%s/profile-image?updatedAt=1" % uid,
                 token=token, timeout=60)
    cache = reply.header("cache-control")
    check("versioned avatar URL is immutable",
          reply.status == 200 and cache == "private, max-age=31536000, immutable",
          reply.status, reply.seconds, "cache-control=%s" % (cache or "absent"))

    reply = call("GET", "/api/users/me", token=token, timeout=25)
    me = reply.json() if isinstance(reply.json(), dict) else {}
    check("GET /api/users/me advertises the uploaded avatar",
          bool(me.get("profileImagePath")), reply.status, reply.seconds,
          "profileImagePath set" if me.get("profileImagePath") else "empty")

    reply = call("DELETE", "/api/users/profile-image", token=token, timeout=25)
    check("DELETE /api/users/profile-image is 204", reply.status == 204,
          reply.status, reply.seconds,
          "avatar removed" if reply.status == 204 else reply.text(80))
    CREATED["profile_image"] = False

    reply = call("GET", "/api/users/%s/profile-image" % uid, token=token, timeout=25)
    check("deleted avatar answers 404", reply.status == 404, reply.status,
          reply.seconds, "gone" if reply.status == 404 else reply.text(80))

    reply = call("GET", "/api/users/me", token=token, timeout=25)
    me = reply.json() if isinstance(reply.json(), dict) else {}
    check("GET /api/users/me no longer advertises an avatar",
          not me.get("profileImagePath"), reply.status, reply.seconds,
          "profileImagePath empty" if not me.get("profileImagePath") else "still set")


# ---------------------------------------------------------------------------
# Family 4: collections, albums, shared links, tags, stacks, memories, people
# ---------------------------------------------------------------------------

def family_collections(token, primary_asset):
    section("4. albums, shared links, tags, stacks, memories, metadata, people")

    reply = json_call("POST", "/api/activities",
                      {"assetId": primary_asset, "type": "comment",
                       "comment": "verify-all-live"}, token=token, timeout=25)
    activity = reply.json() if isinstance(reply.json(), dict) else {}
    if activity.get("id"):
        CREATED["activities"].append(activity["id"])
    expect_status("POST /api/activities (comment)", reply, (200, 201),
                  "id=%s" % str(activity.get("id"))[:8])

    reply = json_call("POST", "/api/activities",
                      {"assetId": primary_asset, "type": "like"}, token=token, timeout=25)
    like = reply.json() if isinstance(reply.json(), dict) else {}
    if like.get("id"):
        CREATED["activities"].append(like["id"])
    expect_status("POST /api/activities (like)", reply, (200, 201),
                  "id=%s" % str(like.get("id"))[:8])

    reply = call("GET", "/api/activities?assetId=%s" % primary_asset, token=token, timeout=25)
    listed = reply.json() if isinstance(reply.json(), list) else []
    expect_status("GET /api/activities", reply, 200, "%d activities" % len(listed))

    removed = 0
    for activity_id in list(CREATED["activities"]):
        reply = call("DELETE", "/api/activities/%s" % activity_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["activities"].remove(activity_id)
            removed += 1
    check("DELETE /api/activities/{id}", not CREATED["activities"], 204, 0.0,
          "%d activities removed" % removed)

    # ---- Shared-link full matrix ----
    reply = json_call("POST", "/api/albums",
                      {"albumName": "verify-all-live shared", "assetIds": [primary_asset]},
                      token=token, timeout=25)
    album = reply.json() if isinstance(reply.json(), dict) else {}
    album_id = album.get("id") or ""
    if album_id:
        CREATED["albums"].append(album_id)
    expect_status("POST /api/albums (shared-link fixture)", reply, (200, 201),
                  "id=%s" % album_id[:8])

    link_password = secrets.token_urlsafe(18)
    link_key = ""
    link_id = ""
    assets_view = []
    if album_id:
        reply = json_call("POST", "/api/shared-links", {
            "type": "ALBUM",
            "albumId": album_id,
            "showMetadata": False,
            "allowDownload": True,
            "password": link_password,
        }, token=token, timeout=25)
        link = reply.json() if isinstance(reply.json(), dict) else {}
        link_key = link.get("key") or ""
        link_id = link.get("id") or ""
        if link_id:
            CREATED["shared_links"].append(link_id)
        expect_status("POST /api/shared-links (ALBUM, password, showMetadata=false)",
                      reply, (200, 201), "id=%s" % str(link_id)[:8])

        reply = call("GET", "/api/albums", token=token, timeout=30)
        albums = reply.json() if isinstance(reply.json(), list) else []
        record = next((a for a in albums
                       if isinstance(a, dict) and a.get("id") == album_id), {})
        check("GET /api/albums reports hasSharedLink == true",
              record.get("hasSharedLink") is True, reply.status, reply.seconds,
              "hasSharedLink=%s" % record.get("hasSharedLink"))

    if link_key:
        encoded_key = urllib.parse.quote(link_key)
        encoded_pass = urllib.parse.quote(link_password)

        reply = call("GET", "/api/shared-links/me?key=%s" % encoded_key, timeout=25)
        check("GET /api/shared-links/me without the password is 401",
              reply.status == 401, reply.status, reply.seconds,
              "anonymous read refused")

        reply = json_call("POST", "/api/shared-links/login?key=%s" % encoded_key,
                          {"key": link_key, "password": link_password}, timeout=25)
        unlocked = reply.json() if isinstance(reply.json(), dict) else {}
        album_view = unlocked.get("album") or {}
        assets_view = album_view.get("assets") or []
        expect_status("POST /api/shared-links/login", reply, (200, 201),
                      "%d album assets" % len(assets_view))
        check("shared-link login returns the album's assets", len(assets_view) > 0,
              reply.status, reply.seconds, "%d assets" % len(assets_view))

        # showMetadata:false has to strip exifInfo, GPS included.
        with_exif = [item for item in assets_view
                     if isinstance(item, dict) and item.get("exifInfo")]
        check("shared link with showMetadata=false strips exifInfo (P1-1)",
              len(with_exif) == 0, reply.status, reply.seconds,
              "%d of %d assets carry exifInfo" % (len(with_exif), len(assets_view)))

        reply = call("GET", "/api/assets/%s/thumbnail?key=%s&password=%s"
                     % (primary_asset, encoded_key, encoded_pass), timeout=60)
        check("GET /api/assets/{id}/thumbnail?key= is a JPEG (P0-2)",
              reply.status == 200 and reply.body[:2] == b"\xff\xd8",
              reply.status, reply.seconds, "%d bytes" % len(reply.body))

        # Both download routes require the ids the caller wants: membership is
        # then checked against the link's own scope, one album read for all ids.
        link_asset_ids = [item.get("id") for item in assets_view
                          if isinstance(item, dict) and item.get("id")]

        reply = json_call("POST", "/api/download/info?key=%s&password=%s"
                          % (encoded_key, encoded_pass),
                          {"albumId": album_id, "assetIds": link_asset_ids},
                          timeout=40)
        info = reply.json() if isinstance(reply.json(), dict) else {}
        total = info.get("totalSize") or info.get("archiveSize")
        expect_status("POST /api/download/info?key=", reply, (200, 201),
                      "totalSize=%s" % total)
        check("download info reports a positive size",
              bool(total) and int(total) > 0, reply.status, reply.seconds,
              "totalSize=%s" % total)

        reply = json_call("POST", "/api/download/archive?key=%s&password=%s"
                          % (encoded_key, encoded_pass),
                          {"albumId": album_id, "assetIds": link_asset_ids},
                          timeout=180)
        archive_ok = False
        members = 0
        if reply.status in (200, 201) and reply.body[:2] == b"PK":
            try:
                with zipfile.ZipFile(io.BytesIO(reply.body)) as bundle:
                    archive_ok = bundle.testzip() is None
                    members = len(bundle.namelist())
            except Exception:
                archive_ok = False
        expect_status("POST /api/download/archive?key=", reply, (200, 201),
                      "%d byte ZIP" % len(reply.body))
        check("shared-link ZIP is a valid archive with its members",
              archive_ok and members > 0 and members == len(assets_view),
              reply.status, reply.seconds,
              "testzip clean=%s, %d members (expected %d)" % (
                  archive_ok, members, len(assets_view)))

        # Turning downloads off must close the archive route, not merely hide it.
        reply = json_call("PATCH", "/api/shared-links/%s" % link_id,
                          {"allowDownload": False}, token=token, timeout=25)
        expect_status("PATCH /api/shared-links/{id} allowDownload=false", reply, 200,
                      "downloads disabled")

        reply = json_call("POST", "/api/download/archive?key=%s&password=%s"
                          % (encoded_key, encoded_pass),
                          {"albumId": album_id, "assetIds": link_asset_ids},
                          timeout=60)
        check("POST /api/download/archive is 403 once downloads are off",
              reply.status == 403, reply.status, reply.seconds, "archive refused")

        reply = call("DELETE", "/api/shared-links/%s" % link_id, token=token, timeout=25)
        expect_status("DELETE /api/shared-links/{id}", reply, 204, "link removed")
        if reply.status == 204 and link_id in CREATED["shared_links"]:
            CREATED["shared_links"].remove(link_id)

    # ---- Tags ----
    reply = json_call("POST", "/api/tags",
                      {"name": "verify-all-live", "color": "#112233"},
                      token=token, timeout=25)
    tag = reply.json() if isinstance(reply.json(), dict) else {}
    tag_id = tag.get("id") or ""
    if tag_id:
        CREATED["tags"].append(tag_id)
    expect_status("POST /api/tags", reply, (200, 201), "id=%s" % str(tag_id)[:8])

    if tag_id:
        reply = json_call("PUT", "/api/tags/%s/assets" % tag_id,
                          {"ids": [primary_asset]}, token=token, timeout=25)
        expect_status("PUT /api/tags/{id}/assets", reply, 200, "asset tagged")
        reply = call("GET", "/api/tags", token=token, timeout=25)
        tags = reply.json() if isinstance(reply.json(), list) else []
        check("GET /api/tags lists the new tag",
              any(isinstance(t, dict) and t.get("id") == tag_id for t in tags),
              reply.status, reply.seconds, "%d tags" % len(tags))
        reply = call("DELETE", "/api/tags/%s" % tag_id, token=token, timeout=25)
        expect_status("DELETE /api/tags/{id}", reply, 204, "tag removed")
        if reply.status == 204 and tag_id in CREATED["tags"]:
            CREATED["tags"].remove(tag_id)

    # ---- Stacks ----
    members = CREATED["assets"][:2]
    if len(members) >= 2:
        reply = json_call("POST", "/api/stacks", {"assetIds": members},
                          token=token, timeout=25)
        stack = reply.json() if isinstance(reply.json(), dict) else {}
        stack_id = stack.get("id") or ""
        if stack_id:
            CREATED["stacks"].append(stack_id)
        expect_status("POST /api/stacks", reply, (200, 201),
                      "id=%s over 2 assets" % str(stack_id)[:8])
        if stack_id:
            reply = call("GET", "/api/stacks", token=token, timeout=25)
            stacks = reply.json() if isinstance(reply.json(), list) else []
            check("GET /api/stacks lists the new stack",
                  any(isinstance(s, dict) and s.get("id") == stack_id for s in stacks),
                  reply.status, reply.seconds, "%d stacks" % len(stacks))
            reply = call("DELETE", "/api/stacks/%s" % stack_id, token=token, timeout=25)
            expect_status("DELETE /api/stacks/{id}", reply, (200, 204), "stack removed")
            if stack_id in CREATED["stacks"]:
                CREATED["stacks"].remove(stack_id)
    else:
        check("POST /api/stacks", False, 0, 0.0,
              "fewer than two test assets were created")

    # ---- Memories (left in place for the sync stream below) ----
    reply = json_call("POST", "/api/memories", {
        "type": "ON_THIS_DAY",
        "data": {"year": 2024},
        "assetIds": [primary_asset],
        "memoryAt": time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime()),
    }, token=token, timeout=25)
    memory = reply.json() if isinstance(reply.json(), dict) else {}
    memory_id = memory.get("id") or ""
    if memory_id:
        CREATED["memories"].append(memory_id)
    expect_status("POST /api/memories", reply, (200, 201),
                  "id=%s" % str(memory_id)[:8])

    reply = call("GET", "/api/memories", token=token, timeout=25)
    memories = reply.json() if isinstance(reply.json(), list) else []
    check("GET /api/memories contains the new memory",
          any(isinstance(m, dict) and m.get("id") == memory_id for m in memories),
          reply.status, reply.seconds, "%d memories" % len(memories))

    # ---- Asset metadata and edits ----
    reply = json_call("PUT", "/api/assets/%s/metadata" % primary_asset,
                      {"items": [{"key": "verify.key", "value": {"ok": True}}]},
                      token=token, timeout=25)
    expect_status("PUT /api/assets/{id}/metadata", reply, 200, "key written")

    reply = call("GET", "/api/assets/%s/metadata" % primary_asset, token=token, timeout=25)
    items = reply.json() if isinstance(reply.json(), list) else []
    stored = any(isinstance(i, dict) and i.get("key") == "verify.key" for i in items)
    check("GET /api/assets/{id}/metadata reads the key back", stored, reply.status,
          reply.seconds, "%d keys" % len(items))

    reply = call("DELETE", "/api/assets/%s/metadata/verify.key" % primary_asset,
                 token=token, timeout=25)
    expect_status("DELETE /api/assets/{id}/metadata/{key}", reply, (200, 204),
                  "key removed")

    reply = json_call("PUT", "/api/assets/%s/edits" % primary_asset,
                      {"edits": [{"action": "crop",
                                  "parameters": {"x": 0, "y": 0}}]},
                      token=token, timeout=25)
    expect_status("PUT /api/assets/{id}/edits", reply, 200, "edits stored")

    reply = call("GET", "/api/assets/%s/edits" % primary_asset, token=token, timeout=25)
    stored_edits = reply.json() if isinstance(reply.json(), dict) else {}
    expect_status("GET /api/assets/{id}/edits", reply, 200,
                  "%d bytes of edits" % len(reply.body) if stored_edits else "")

    reply = call("DELETE", "/api/assets/%s/edits" % primary_asset, token=token, timeout=25)
    expect_status("DELETE /api/assets/{id}/edits", reply, (200, 204), "edits cleared")

    # ---- People ----
    reply = json_call("POST", "/api/people", {"name": "verify-all-live"},
                      token=token, timeout=25)
    person = reply.json() if isinstance(reply.json(), dict) else {}
    person_id = person.get("id") or ""
    if person_id:
        CREATED["people"].append(person_id)
    expect_status("POST /api/people", reply, (200, 201),
                  "id=%s" % str(person_id)[:8])

    if person_id:
        reply = json_call("PATCH", "/api/people/%s" % person_id,
                          {"name": "verify-all-live renamed", "isHidden": True},
                          token=token, timeout=25)
        updated = reply.json() if isinstance(reply.json(), dict) else {}
        check("PATCH /api/people/{id} renames and hides",
              reply.status == 200 and updated.get("name") == "verify-all-live renamed",
              reply.status, reply.seconds, "name=%s, isHidden=%s" % (
                  updated.get("name"), updated.get("isHidden")))
        reply = call("DELETE", "/api/people/%s" % person_id, token=token, timeout=25)
        expect_status("DELETE /api/people/{id}", reply, (200, 204), "person removed")
        if person_id in CREATED["people"]:
            CREATED["people"].remove(person_id)

    return album_id


# ---------------------------------------------------------------------------
# Family 4b: Immich v4.0.1 parity contracts
# ---------------------------------------------------------------------------

def family_v4_parity(token, primary):
    section("4b. Immich v4.0.1 parity contracts")
    if not primary:
        check("v4 parity fixture requires a primary asset", False, 0, 0.0,
              "family upload did not return an asset")
        return

    # Two albums make the pin ordering observable without depending on any
    # pre-existing scratch-account data. Both ids stay in CREATED for finally.
    album_ids = []
    for label in ("pinned", "unpinned"):
        reply = json_call("POST", "/api/albums",
                          {"albumName": "verify-all-live v4 " + label},
                          token=token, timeout=25)
        payload = reply.json()
        if not isinstance(payload, dict):
            payload = {}
        album_id = payload.get("id") or ""
        if album_id:
            CREATED["albums"].append(album_id)
            album_ids.append(album_id)
        check("POST /api/albums (v4 %s fixture)" % label,
              reply.status == 201 and bool(album_id), reply.status, reply.seconds,
              "id=%s" % album_id[:8] if album_id else "no album id")

    if len(album_ids) != 2:
        check("v4 album pinning fixtures", False, 0, 0.0,
              "two albums are required")
    else:
        pinned_id, unpinned_id = album_ids
        reply = json_call("PATCH", "/api/albums/%s" % pinned_id,
                          {"isPinned": True}, token=token, timeout=25)
        pinned = reply.json()
        if not isinstance(pinned, dict):
            pinned = {}
        check("PATCH /api/albums/{id} pins an album",
              reply.status == 200 and pinned.get("isPinned") is True,
              reply.status, reply.seconds, "isPinned=%s" % pinned.get("isPinned"))

        reply = call("GET", "/api/albums", token=token, timeout=30)
        albums = reply.json()
        if not isinstance(albums, list):
            albums = []
        by_id = {row.get("id"): row for row in albums if isinstance(row, dict)}
        pinned_row = by_id.get(pinned_id, {})
        unpinned_row = by_id.get(unpinned_id, {})
        pinned_index = next((index for index, row in enumerate(albums)
                             if isinstance(row, dict) and row.get("id") == pinned_id), -1)
        unpinned_index = next((index for index, row in enumerate(albums)
                               if isinstance(row, dict) and row.get("id") == unpinned_id), -1)
        check("GET /api/albums v4 DTO has boolean isPinned",
              reply.status == 200
              and pinned_row.get("isPinned") is True
              and unpinned_row.get("isPinned") is False
              and isinstance(pinned_row.get("isPinned"), bool)
              and isinstance(unpinned_row.get("isPinned"), bool),
              reply.status, reply.seconds,
              "pinned=%s unpinned=%s" % (pinned_row.get("isPinned"),
                                          unpinned_row.get("isPinned")))
        check("GET /api/albums orders pinned album before unpinned",
              0 <= pinned_index < unpinned_index, reply.status, reply.seconds,
              "pinned index=%d unpinned index=%d" % (pinned_index, unpinned_index))

        reply = sync_stream(token, types=["PendingResetV1", "AlbumsV3"])
        pinned_line = None
        for record in getattr(reply, "records", []):
            data = record.get("data")
            if (record.get("type") == "AlbumV3" and isinstance(data, dict)
                    and data.get("id") == pinned_id):
                pinned_line = record
                break
        pinned_data = pinned_line.get("data") if pinned_line else {}
        check("POST /api/sync/stream v4 emits pinned AlbumV3",
              reply.status == 200 and getattr(reply, "complete", False)
              and isinstance(pinned_data, dict)
              and pinned_data.get("isPinned") is True,
              reply.status, reply.seconds,
              "lines=%d, complete=%s" % (getattr(reply, "lines", 0),
                                          getattr(reply, "complete", False)))

        reply = json_call("PATCH", "/api/albums/%s" % pinned_id,
                          {"isPinned": False}, token=token, timeout=25)
        unpinned = reply.json()
        if not isinstance(unpinned, dict):
            unpinned = {}
        check("PATCH /api/albums/{id} unpins an album",
              reply.status == 200 and unpinned.get("isPinned") is False,
              reply.status, reply.seconds, "isPinned=%s" % unpinned.get("isPinned"))

    # Immich v4.0.1: GET /api/albums/{id}/contributions returns the per-owner
    # asset counts. The scratch album holds the primary asset, so the scratch
    # user must appear with assetCount >= 1.
    reply = json_call("POST", "/api/albums",
                      {"albumName": "verify-all-live v4.0.1 contributions",
                       "assetIds": [primary]},
                      token=token, timeout=25)
    contrib_album = reply.json()
    if not isinstance(contrib_album, dict):
        contrib_album = {}
    contrib_album_id = contrib_album.get("id") or ""
    if contrib_album_id:
        CREATED["albums"].append(contrib_album_id)
    check("POST /api/albums (v4.0.1 contributions fixture)",
          reply.status == 201 and bool(contrib_album_id), reply.status, reply.seconds,
          "id=%s" % contrib_album_id[:8] if contrib_album_id else "no album id")

    if contrib_album_id:
        reply = call("GET", "/api/albums/%s/contributions" % contrib_album_id,
                     token=token, timeout=25)
        contributions = reply.json()
        if not isinstance(contributions, list):
            contributions = []
        scratch_id = STATE.get("user_id") or ""
        scratch_row = next((row for row in contributions
                            if isinstance(row, dict)
                            and row.get("userId") == scratch_id), None)
        scratch_count = (scratch_row or {}).get("assetCount") or 0
        check("GET /api/albums/{id}/contributions lists the scratch user",
              reply.status == 200 and scratch_row is not None
              and scratch_count >= 1,
              reply.status, reply.seconds,
              "rows=%d scratch assetCount=%s" % (len(contributions), scratch_count))

    # Bulk tag search and bulk untag use the v4 request and response shapes.
    reply = json_call("POST", "/api/tags",
                      {"name": "verify-all-live-v4", "color": "#112233"},
                      token=token, timeout=25)
    tag = reply.json()
    if not isinstance(tag, dict):
        tag = {}
    tag_id = tag.get("id") or ""
    if tag_id:
        CREATED["tags"].append(tag_id)
    check("POST /api/tags (v4 bulk fixture)",
          reply.status in (200, 201) and bool(tag_id), reply.status, reply.seconds,
          "id=%s" % tag_id[:8] if tag_id else "no tag id")

    if tag_id:
        reply = json_call("PUT", "/api/tags/assets",
                          {"tagIds": [tag_id], "assetIds": [primary]},
                          token=token, timeout=25)
        expect_status("PUT /api/tags/assets (v4 tag fixture)", reply, 200,
                      "asset tagged")
        reply = json_call("POST", "/api/tags/assets/search",
                          {"assetIds": [primary]}, token=token, timeout=25)
        rows = reply.json()
        if not isinstance(rows, list):
            rows = []
        tagged = any(isinstance(row, dict) and row.get("tagId") == tag_id
                     and primary in (row.get("assetIds") or []) for row in rows)
        check("POST /api/tags/assets/search returns the tagged asset",
              reply.status == 200 and tagged, reply.status, reply.seconds,
              "%d tag rows" % len(rows))

        reply = json_call("DELETE", "/api/tags/assets",
                          {"tagIds": [tag_id], "assetIds": [primary]},
                          token=token, timeout=25)
        expect_status("DELETE /api/tags/assets (v4 bulk untag)", reply, 200,
                      "bulk untag accepted")
        reply = json_call("POST", "/api/tags/assets/search",
                          {"assetIds": [primary]}, token=token, timeout=25)
        rows = reply.json()
        if not isinstance(rows, list):
            rows = []
        check("POST /api/tags/assets/search is empty after bulk untag",
              reply.status == 200 and not rows, reply.status, reply.seconds,
              "%d tag rows" % len(rows))

        # PATCH twin for tags, followed by a read-back of the persisted fields.
        patched_name = "verify-all-live-v4-renamed"
        reply = json_call("PATCH", "/api/tags/%s" % tag_id,
                          {"name": patched_name, "color": "#445566"},
                          token=token, timeout=25)
        updated = reply.json()
        if not isinstance(updated, dict):
            updated = {}
        check("PATCH /api/tags/{id} updates persisted fields",
              reply.status == 200 and updated.get("name") == patched_name
              and updated.get("color") == "#445566",
              reply.status, reply.seconds, "name=%s color=%s" % (
                  updated.get("name"), updated.get("color")))
        reply = call("GET", "/api/tags/%s" % tag_id, token=token, timeout=25)
        persisted = reply.json()
        if not isinstance(persisted, dict):
            persisted = {}
        check("GET /api/tags/{id} confirms the PATCH",
              reply.status == 200 and persisted.get("name") == patched_name
              and persisted.get("color") == "#445566",
              reply.status, reply.seconds, "name=%s color=%s" % (
                  persisted.get("name"), persisted.get("color")))

    # Both coordinate filter values are valid and must return JSON lists.
    for value in ("true", "false"):
        reply = call("GET", "/api/timeline/buckets?hasCoordinates=%s" % value,
                     token=token, timeout=30)
        payload = reply.json()
        check("GET /api/timeline/buckets?hasCoordinates=%s is a JSON list" % value,
              reply.status == 200 and isinstance(payload, list),
              reply.status, reply.seconds, "%d buckets" % len(payload)
              if isinstance(payload, list) else "not a list")

    reply = call("GET", "/api/notifications/apprise/tags", token=token, timeout=25)
    apprise = reply.json()
    if not isinstance(apprise, dict):
        apprise = {}
    check("GET /api/notifications/apprise/tags is disabled with no tags",
          reply.status == 200 and apprise.get("enabled") is False
          and apprise.get("tags") == [], reply.status, reply.seconds,
          "enabled=%s tags=%s" % (apprise.get("enabled"), apprise.get("tags")))

    reply = call("GET", "/api/users/me/preferences", token=token, timeout=25)
    preferences = reply.json()
    if not isinstance(preferences, dict):
        preferences = {}
    apprise_preferences = preferences.get("appriseNotifications")
    check("UserPreferencesResponseDto has appriseNotifications object",
          reply.status == 200 and isinstance(apprise_preferences, dict),
          reply.status, reply.seconds, "appriseNotifications present=%s"
          % isinstance(apprise_preferences, dict))

    # Memory PATCH twin and its read-back.
    reply = json_call("POST", "/api/memories", {
        "type": "ON_THIS_DAY", "data": {"year": 2024}, "assetIds": [primary],
        "memoryAt": time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime()),
    }, token=token, timeout=25)
    memory = reply.json()
    if not isinstance(memory, dict):
        memory = {}
    memory_id = memory.get("id") or ""
    if memory_id:
        CREATED["memories"].append(memory_id)
    check("POST /api/memories (v4 PATCH fixture)",
          reply.status in (200, 201) and bool(memory_id), reply.status, reply.seconds,
          "id=%s" % memory_id[:8] if memory_id else "no memory id")
    if memory_id:
        reply = json_call("PATCH", "/api/memories/%s" % memory_id,
                          {"isSaved": True}, token=token, timeout=25)
        updated = reply.json()
        if not isinstance(updated, dict):
            updated = {}
        check("PATCH /api/memories/{id} saves the memory",
              reply.status == 200 and updated.get("isSaved") is True,
              reply.status, reply.seconds, "isSaved=%s" % updated.get("isSaved"))
        reply = call("GET", "/api/memories/%s" % memory_id, token=token, timeout=25)
        persisted = reply.json()
        if not isinstance(persisted, dict):
            persisted = {}
        check("GET /api/memories/{id} confirms isSaved",
              reply.status == 200 and persisted.get("isSaved") is True,
              reply.status, reply.seconds, "isSaved=%s" % persisted.get("isSaved"))

    # Use two existing scratch assets for a stack; create one only if an earlier
    # family could not provide a second asset.
    secondary = next((asset_id for asset_id in CREATED["assets"]
                      if asset_id and asset_id != primary), "")
    if not secondary:
        stamp = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())
        device = "verify-all-live-v4-" + secrets.token_hex(4)
        reply = post_asset(token, "verify-v4-stack.jpg", {
            "deviceAssetId": device + "-stack",
            "deviceId": device,
            "fileCreatedAt": stamp,
            "fileModifiedAt": stamp,
        }, unique_jpeg("v4-stack"))
        payload = reply.json()
        if not isinstance(payload, dict):
            payload = {}
        secondary = payload.get("id") or ""
        if secondary:
            CREATED["assets"].append(secondary)
        check("POST /api/assets (v4 stack fixture)",
              reply.status == 201 and bool(secondary), reply.status, reply.seconds,
              "id=%s" % secondary[:8] if secondary else "no asset id")

    if secondary:
        reply = json_call("POST", "/api/stacks", {"assetIds": [primary, secondary]},
                          token=token, timeout=25)
        stack = reply.json()
        if not isinstance(stack, dict):
            stack = {}
        stack_id = stack.get("id") or ""
        if stack_id:
            CREATED["stacks"].append(stack_id)
        check("POST /api/stacks (v4 PATCH fixture)",
              reply.status in (200, 201) and bool(stack_id), reply.status, reply.seconds,
              "id=%s" % stack_id[:8] if stack_id else "no stack id")
        if stack_id:
            reply = json_call("PATCH", "/api/stacks/%s" % stack_id,
                              {"primaryAssetId": secondary}, token=token, timeout=25)
            updated = reply.json()
            if not isinstance(updated, dict):
                updated = {}
            check("PATCH /api/stacks/{id} changes the primary asset",
                  reply.status == 200 and updated.get("primaryAssetId") == secondary,
                  reply.status, reply.seconds, "primaryAssetId=%s" % updated.get("primaryAssetId"))
            reply = call("GET", "/api/stacks/%s" % stack_id, token=token, timeout=25)
            persisted = reply.json()
            if not isinstance(persisted, dict):
                persisted = {}
            check("GET /api/stacks/{id} confirms the primary asset",
                  reply.status == 200 and persisted.get("primaryAssetId") == secondary,
                  reply.status, reply.seconds,
                  "primaryAssetId=%s" % persisted.get("primaryAssetId"))
    else:
        check("POST /api/stacks (v4 PATCH fixture)", False, 0, 0.0,
              "two assets are required")

    # A child session lets the PATCH test avoid changing the caller's own sync
    # state. Its response can contain a token; only the non-secret id is used.
    reply = json_call("POST", "/api/sessions", {
        "deviceType": "verify-all-live-v4", "deviceOS": "linux",
    }, token=token, timeout=25)
    session = reply.json()
    if not isinstance(session, dict):
        session = {}
    session_id = session.get("id") or ""
    if session_id:
        CREATED["sessions"].append(session_id)
    check("POST /api/sessions (v4 PATCH fixture)",
          reply.status == 201 and bool(session_id), reply.status, reply.seconds,
          "id=%s" % session_id[:8] if session_id else "no session id")
    if session_id:
        reply = json_call("PATCH", "/api/sessions/%s" % session_id,
                          {"isPendingSyncReset": True}, token=token, timeout=25)
        updated = reply.json()
        if not isinstance(updated, dict):
            updated = {}
        check("PATCH /api/sessions/{id} sets pending reset",
              reply.status == 200 and updated.get("isPendingSyncReset") is True,
              reply.status, reply.seconds,
              "isPendingSyncReset=%s" % updated.get("isPendingSyncReset"))
        reply = call("GET", "/api/sessions", token=token, timeout=25)
        sessions = reply.json()
        if not isinstance(sessions, list):
            sessions = []
        persisted = next((row for row in sessions if isinstance(row, dict)
                          and row.get("id") == session_id), {})
        check("GET /api/sessions confirms pending reset",
              reply.status == 200 and persisted.get("isPendingSyncReset") is True,
              reply.status, reply.seconds,
              "isPendingSyncReset=%s" % persisted.get("isPendingSyncReset"))

    # API-key creation can return a secret. It is never included in a detail;
    # only the id is retained for the PATCH and cleanup checks.
    reply = json_call("POST", "/api/api-keys", {
        "name": "verify-all-live-v4", "permissions": ["all"],
    }, token=token, timeout=25)
    key = reply.json()
    if not isinstance(key, dict):
        key = {}
    key_id = key.get("id") or ""
    if key_id:
        CREATED["api_keys"].append(key_id)
    check("POST /api/api-keys (v4 PATCH fixture)",
          reply.status == 201 and bool(key_id), reply.status, reply.seconds,
          "id=%s" % key_id[:8] if key_id else "no API key id")
    if key_id:
        patched_name = "verify-all-live-v4-key-renamed"
        reply = json_call("PATCH", "/api/api-keys/%s" % key_id,
                          {"name": patched_name}, token=token, timeout=25)
        updated = reply.json()
        if not isinstance(updated, dict):
            updated = {}
        check("PATCH /api/api-keys/{id} renames the key",
              reply.status == 200 and updated.get("name") == patched_name,
              reply.status, reply.seconds, "name=%s" % updated.get("name"))
        reply = call("GET", "/api/api-keys/%s" % key_id, token=token, timeout=25)
        persisted = reply.json()
        if not isinstance(persisted, dict):
            persisted = {}
        check("GET /api/api-keys/{id} confirms the rename",
              reply.status == 200 and persisted.get("name") == patched_name,
              reply.status, reply.seconds, "name=%s" % persisted.get("name"))

    # Every fixture above remains in CREATED; the outer finally block removes it.


def family_v4_auth_code(token):
    section("4c. Immich v4.0.1 PKCE auth code exchange")
    verifier = secrets.token_urlsafe(48)
    challenge = base64.urlsafe_b64encode(
        hashlib.sha256(verifier.encode("utf-8")).digest()).rstrip(b"=").decode("ascii")
    reply = json_call("POST", "/api/auth/code", {"codeChallenge": challenge},
                      token=token, timeout=25)
    payload = reply.json()
    if not isinstance(payload, dict):
        payload = {}
    code = payload.get("code") or ""
    check("POST /api/auth/code issues a PKCE code",
          reply.status == 201 and bool(code), reply.status, reply.seconds,
          "code issued" if reply.status == 201 and code else "code missing")
    if not code:
        return

    # Keep every credential in memory only. The finally block closes any session
    # left by a failed exchange or an unexpected replay response.
    tokens_to_close = []
    try:
        reply = json_call("POST", "/api/auth/exchange", {
            "code": code, "codeVerifier": verifier,
            "deviceType": "verify-all-live-v4", "deviceOS": "linux",
        }, timeout=25)
        payload = reply.json()
        if not isinstance(payload, dict):
            payload = {}
        new_token = payload.get("accessToken") or ""
        if new_token:
            tokens_to_close.append(new_token)
        check("POST /api/auth/exchange issues an access token",
              reply.status == 201 and bool(new_token), reply.status, reply.seconds,
              "access token issued" if reply.status == 201 and new_token
              else "access token missing")
        if not new_token:
            return

        reply = call("GET", "/api/users/me", token=new_token, timeout=20)
        check("GET /api/users/me with the exchanged token",
              reply.status == 200, reply.status, reply.seconds,
              "session accepted" if reply.status == 200 else "session refused")

        reply = json_call("POST", "/api/auth/exchange", {
            "code": code, "codeVerifier": verifier,
        }, timeout=25)
        replay = reply.json()
        if not isinstance(replay, dict):
            replay = {}
        replay_token = replay.get("accessToken") or ""
        if replay_token:
            tokens_to_close.append(replay_token)
        check("POST /api/auth/exchange rejects a replay",
              reply.status == 401, reply.status, reply.seconds,
              "replay refused" if reply.status == 401 else "replay accepted")

        reply = json_call("POST", "/api/auth/logout", {}, token=new_token, timeout=25)
        check("POST /api/auth/logout with the exchanged token",
              reply.status == 200, reply.status, reply.seconds,
              "session closed" if reply.status == 200 else "logout failed")
        if reply.status == 200 and new_token in tokens_to_close:
            tokens_to_close.remove(new_token)
    finally:
        for credential in tokens_to_close:
            json_call("POST", "/api/auth/logout", {}, token=credential, timeout=25)


# ---------------------------------------------------------------------------
# Family 5: sync v2, search v3.2, live socket events
# ---------------------------------------------------------------------------

def sync_stream(token, deadline_seconds=20.0, types=None):
    """POST a sync request and read until SyncCompleteV1, the deadline or a cap."""
    started = time.monotonic()
    connection = None
    try:
        connection = connect(deadline_seconds)
        connection.request("POST", "/api/sync/stream",
                           body=json.dumps({"reset": False,
                                            "types": SYNC_TYPES if types is None else types}).encode(),
                           headers={
                               "User-Agent": USER_AGENT,
                               "Accept": "application/json",
                               "Content-Type": "application/json",
                               "Origin": ORIGIN,
                               "Referer": BASE + "/",
                               "Authorization": "Bearer " + token,
                           })
        response = connection.getresponse()
        reply = Reply(response.status, b"", {}, time.monotonic() - started)
        reply.complete = False
        reply.lines = 0
        reply.types = set()
        reply.records = []
        if response.status != 200:
            reply.body = response.read()
            return reply
        read = 0
        while read < (16 << 20):
            line = response.readline()
            if not line:
                break
            read += len(line)
            if not line.strip():
                continue
            reply.lines += 1
            try:
                record = json.loads(line.decode("utf-8"))
            except Exception:
                record = None
            if isinstance(record, dict):
                reply.records.append(record)
                kind = record.get("type") or ""
                if kind:
                    reply.types.add(kind)
                if kind == "SyncCompleteV1":
                    reply.complete = True
                    break
            if time.monotonic() - started > deadline_seconds:
                break
        return reply
    except Exception as err:
        # Request URLs and response data can carry credentials; never log them.
        return Reply(0, b"", {}, time.monotonic() - started,
                     type(err).__name__)
    finally:
        if connection is not None:
            connection.close()


def family_sync_search_live(token, primary):
    section("5. sync stream v2, search v3.2 filters, live socket events")

    reply = sync_stream(token)
    ok = (reply.status == 200 and getattr(reply, "complete", False)
          and reply.seconds < 3.0)
    check("POST /api/sync/stream (%d types, TTFB < 3s)" % len(SYNC_TYPES), ok,
          reply.status, reply.seconds,
          "%d lines, SyncCompleteV1 %s" % (
              getattr(reply, "lines", 0),
              "received" if getattr(reply, "complete", False) else "MISSING"))

    kinds = getattr(reply, "types", set())
    check("sync stream emits MemoryV1", "MemoryV1" in kinds, reply.status,
          reply.seconds,
          "MemoryV1 %s" % ("present" if "MemoryV1" in kinds else "MISSING"))
    check("sync stream emits MemoryToAssetV1", "MemoryToAssetV1" in kinds,
          reply.status, reply.seconds,
          "MemoryToAssetV1 %s" % ("present" if "MemoryToAssetV1" in kinds else "MISSING"))
    check("sync stream uses MemoryV1, not MemoriesV1", "MemoriesV1" not in kinds,
          reply.status, reply.seconds,
          "MemoriesV1 %s" % ("LEAKED" if "MemoriesV1" in kinds else "absent"))
    check("sync stream emits AlbumAssetCreateV2", "AlbumAssetCreateV2" in kinds,
          reply.status, reply.seconds,
          "AlbumAssetCreateV2 %s" % (
              "present" if "AlbumAssetCreateV2" in kinds else "MISSING"))

    # sync ack: write, read, clear.
    reply = json_call("POST", "/api/sync/ack", {"acks": []}, token=token, timeout=20)
    expect_status("POST /api/sync/ack", reply, (200, 204), "ack written")

    reply = call("GET", "/api/sync/ack", token=token, timeout=20)
    expect_status("GET /api/sync/ack", reply, 200, "%d bytes" % len(reply.body))

    reply = call("DELETE", "/api/sync/ack", body=b"{}",
                 headers={"Content-Type": "application/json"},
                 token=token, timeout=20)
    expect_status("DELETE /api/sync/ack", reply, (200, 204), "acks cleared")

    # Nested v3.2 search filter, with a second page through the cursor.
    reply = json_call("POST", "/api/search/metadata",
                      {"filter": {"type": {"eq": "IMAGE"}}, "size": 2},
                      token=token, timeout=30)
    payload = reply.json() if isinstance(reply.json(), dict) else {}
    block = payload.get("assets") or {}
    first_page = (block.get("items") or []) if isinstance(block, dict) else []
    cursor = payload.get("nextCursor") or (
        block.get("nextPage") if isinstance(block, dict) else None)
    expect_status("POST /api/search/metadata (nested v3.2 filter)", reply, 200,
                  "%d items, nextCursor=%s" % (len(first_page), cursor))
    check("search v3.2 filter returns a first page", len(first_page) > 0,
          reply.status, reply.seconds, "%d items" % len(first_page))
    check("search v3.2 answers a nextCursor", bool(cursor), reply.status,
          reply.seconds, "nextCursor=%s" % cursor)

    if cursor:
        reply = json_call("POST", "/api/search/metadata",
                          {"filter": {"type": {"eq": "IMAGE"}}, "size": 2,
                           "cursor": str(cursor)}, token=token, timeout=30)
        second = reply.json() if isinstance(reply.json(), dict) else {}
        block = second.get("assets") or {}
        second_items = (block.get("items") or []) if isinstance(block, dict) else []
        first_ids = {a.get("id") for a in first_page if isinstance(a, dict)}
        second_ids = {a.get("id") for a in second_items if isinstance(a, dict)}
        check("search cursor page 2 returns the next items",
              reply.status == 200 and len(second_items) > 0
              and not (first_ids & second_ids), reply.status, reply.seconds,
              "%d items, %d overlap" % (len(second_items), len(first_ids & second_ids)))

    live_socket(token, primary)


def live_socket(token, primary):
    """Engine.IO v4 polling: handshake, connect, mutate, receive, close."""
    reply = call("GET", "/api/socket.io/?EIO=4&transport=polling", token=token, timeout=20)
    opening = reply.body.decode("utf-8", "replace")
    match = re.search(r'"sid"\s*:\s*"([^"]+)"', opening)
    sid = match.group(1) if match else ""
    ok = reply.status == 200 and opening.startswith("0") and bool(sid)
    check("GET /api/socket.io handshake opens a session", ok, reply.status,
          reply.seconds, "sid issued" if sid else "no sid in the open packet")
    if not sid:
        return

    reply = call("POST", "/api/socket.io/?EIO=4&transport=polling&sid=%s" % sid,
                 body=b"40", headers={"Content-Type": "text/plain;charset=UTF-8"},
                 token=token, timeout=20)
    check("POST /api/socket.io namespace connect", reply.status == 200,
          reply.status, reply.seconds, "namespace joined")

    # The namespace connect enqueues its own ack packet. A poll started next
    # returns that ack immediately and no event, which is not a missing event.
    # Drain it first, so the poll that follows has nothing queued and blocks
    # until the mutation actually fires.
    drain = call("GET", "/api/socket.io/?EIO=4&transport=polling&sid=%s" % sid,
                 token=token, timeout=10)

    # Poll in the background, then mutate an asset and wait for the event.
    mailbox = {}

    def poll():
        mailbox["reply"] = call(
            "GET", "/api/socket.io/?EIO=4&transport=polling&sid=%s" % sid,
            token=token, timeout=25)

    worker = threading.Thread(target=poll)
    worker.start()
    time.sleep(0.4)

    target = primary
    if target:
        json_call("PATCH", "/api/assets/%s" % target, {"isFavorite": False},
                  token=token, timeout=25)
    worker.join(8.0)

    reply = mailbox.get("reply")
    received = reply.body.decode("utf-8", "replace") if reply else ""
    ok = bool(reply) and reply.status == 200 and "on_asset_update" in received
    check("live poll receives on_asset_update within 5s", ok,
          reply.status if reply else 0, reply.seconds if reply else 0.0,
          "event delivered" if ok else "no on_asset_update packet (drained ack %d bytes)"
          % len(drain.body))

    reply = call("POST", "/api/socket.io/?EIO=4&transport=polling&sid=%s" % sid,
                 body=b"1", headers={"Content-Type": "text/plain;charset=UTF-8"},
                 token=token, timeout=20)
    check("POST /api/socket.io close packet", reply.status == 200, reply.status,
          reply.seconds, "session closed cleanly")


# ---------------------------------------------------------------------------
# Family 6: read-only latency on the primary library
# ---------------------------------------------------------------------------

def family_primary():
    section("6. primary library read-only latency checks")

    if not ADMIN_KEY:
        check("primary library read-only checks", True, "SKIP", 0.0,
              "STAINICH_ADMIN_KEY_FILE not set")
        return

    reply = call("GET", "/api/users/me", admin=True, timeout=30)
    if reply.status != 200:
        check("primary library admin key authenticates", False, reply.status,
              reply.seconds, reply.error or "key refused")
        return
    STATE["admin_ok"] = True
    expect_status("GET /api/users/me (admin key)", reply, 200, "read-only identity")
    check("GET /api/users/me under 1s", reply.seconds < 1.0, reply.status,
          reply.seconds, "%.0f ms" % (reply.seconds * 1000.0))

    reply = call("GET", "/api/stainich/stats", admin=True, timeout=30)
    stats = reply.json() if isinstance(reply.json(), dict) else {}
    database = stats.get("database") or {}
    expect_status("GET /api/stainich/stats", reply, 200,
                  "photos=%s videos=%s albums=%s people=%s" % (
                      database.get("photos"), database.get("videos"),
                      database.get("albums"), database.get("people")))

    # /search/explore answers one group per field, and the cities live in that
    # group's "items", each carrying the count of assets the place holds.
    reply = call("GET", "/api/search/explore", admin=True, timeout=40)
    groups = reply.json() if isinstance(reply.json(), list) else []
    group = next((g for g in groups if isinstance(g, dict)
                  and g.get("fieldName") == "exifInfo.city"), {})
    cities = (group.get("items") or []) if isinstance(group, dict) else []
    counted = [item for item in cities
               if isinstance(item, dict) and (item.get("count") or 0) > 0]
    check("GET /api/search/explore under 1s", reply.seconds < 1.0, reply.status,
          reply.seconds, "%d cities" % len(cities))
    check("GET /api/search/explore returns 12 cities", len(cities) == 12,
          reply.status, reply.seconds, "%d cities in the exifInfo.city group"
          % len(cities))
    check("GET /api/search/explore items carry counts",
          len(cities) > 0 and len(counted) == len(cities), reply.status,
          reply.seconds, "%d/%d with count > 0" % (len(counted), len(cities)))

    reply = call("GET", "/api/search/cities", admin=True, timeout=40)
    cities = reply.json() if isinstance(reply.json(), list) else []
    check("GET /api/search/cities under 1s", reply.seconds < 1.0, reply.status,
          reply.seconds, "%d cities" % len(cities))
    check("GET /api/search/cities returns 97+ cities", len(cities) >= 97,
          reply.status, reply.seconds, "%d cities" % len(cities))

    reply = call("GET", "/api/duplicates", admin=True, timeout=40)
    expect_status("GET /api/duplicates", reply, 200,
                  "under 1s" if reply.seconds < 1.0 else "slow")
    check("GET /api/duplicates under 1s", reply.seconds < 1.0, reply.status,
          reply.seconds, "%.0f ms" % (reply.seconds * 1000.0))

    reply = call("GET", "/api/view/folder/unique-paths", admin=True, timeout=40)
    folders = reply.json() if isinstance(reply.json(), list) else []
    check("GET /api/view/folder/unique-paths under 1s", reply.seconds < 1.0,
          reply.status, reply.seconds, "%d folders" % len(folders))
    check("GET /api/view/folder/unique-paths returns 900+ folders",
          len(folders) >= 900, reply.status, reply.seconds,
          "%d folders" % len(folders))

    reply = call("GET", "/api/albums", admin=True, timeout=40)
    albums = reply.json() if isinstance(reply.json(), list) else []
    check("GET /api/albums under 1.5s", reply.seconds < 1.5, reply.status,
          reply.seconds, "%d albums" % len(albums))

    reply = call("GET", "/api/jobs", admin=True, timeout=40)
    expect_status("GET /api/jobs", reply, 200,
                  "under 1s" if reply.seconds < 1.0 else "slow")
    check("GET /api/jobs under 1s", reply.seconds < 1.0, reply.status,
          reply.seconds, "%.0f ms" % (reply.seconds * 1000.0))

    reply = call("GET", "/api/queues", admin=True, timeout=40)
    expect_status("GET /api/queues", reply, 200,
                  "under 1s" if reply.seconds < 1.0 else "slow")
    check("GET /api/queues under 1s", reply.seconds < 1.0, reply.status,
          reply.seconds, "%.0f ms" % (reply.seconds * 1000.0))

    reply = call("GET", "/api/memories", admin=True, timeout=40)
    memories = reply.json() if isinstance(reply.json(), list) else []
    check("GET /api/memories under 1.5s", reply.seconds < 1.5, reply.status,
          reply.seconds, "%d memories" % len(memories))

    reply = call("GET", "/api/map/markers", admin=True, timeout=40)
    markers = reply.json() if isinstance(reply.json(), list) else []
    check("GET /api/map/markers under 4s", reply.seconds < 4.0, reply.status,
          reply.seconds, "%d markers" % len(markers))

    reply = call("GET", "/api/admin/integrity/summary", admin=True, timeout=40)
    expect_status("GET /api/admin/integrity/summary", reply, 200,
                  "under 1s" if reply.seconds < 1.0 else "slow")
    check("GET /api/admin/integrity/summary under 1s", reply.seconds < 1.0,
          reply.status, reply.seconds, "%.0f ms" % (reply.seconds * 1000.0))

    reply = call("GET", "/api/server/storage", admin=True, timeout=40)
    expect_status("GET /api/server/storage", reply, 200, "storage reported")

    reply = call("GET", "/api/server/statistics", admin=True, timeout=40)
    expect_status("GET /api/server/statistics", reply, 200, "statistics reported")

    # Phase 6: the admin key always opens /metrics regardless of the
    # metrics_enabled flag, and the scrape must carry the expected series.
    reply = call("GET", "/metrics", admin=True, timeout=30)
    ct = reply.header("content-type")
    body = reply.body.decode("utf-8", "replace")
    check("GET /metrics with admin key is 200 text/plain",
          reply.status == 200 and "text/plain" in ct,
          reply.status, reply.seconds, "content-type=%s" % (ct or "absent"))
    for needle in ("stainich_up 1", "stainich_info{", "stainich_assets_total",
                   "go_goroutines"):
        check("GET /metrics body contains %r" % needle,
              reply.status == 200 and needle in body,
              reply.status, reply.seconds,
              "present" if needle in body else "MISSING")


# ---------------------------------------------------------------------------
# Family 7: guaranteed cleanup
# ---------------------------------------------------------------------------

def cleanup():
    """Remove everything this run created, then prove the assets are gone."""
    section("7. cleanup")
    token = STATE["token"]

    # The avatar is the one thing a failed upload leaves behind: it is a file on
    # disk plus a path on the user row, and the scratch account must end where it
    # started. The family clears the flag itself when its delete succeeded.
    if CREATED.get("profile_image"):
        reply = call("DELETE", "/api/users/profile-image", token=token, timeout=25)
        check("DELETE /api/users/profile-image (safety net)",
              reply.status in (200, 204), reply.status, reply.seconds,
              "no avatar left behind" if reply.status in (200, 204)
              else reply.text(80))
        CREATED["profile_image"] = False

    for memory_id in list(CREATED["memories"]):
        reply = call("DELETE", "/api/memories/%s" % memory_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["memories"].remove(memory_id)
    check("DELETE /api/memories/{id}", not CREATED["memories"], 204, 0.0,
          "memories removed")

    for link_id in list(CREATED["shared_links"]):
        reply = call("DELETE", "/api/shared-links/%s" % link_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["shared_links"].remove(link_id)
    check("DELETE /api/shared-links/{id}", not CREATED["shared_links"], 204, 0.0,
          "shared links removed")

    for activity_id in list(CREATED["activities"]):
        reply = call("DELETE", "/api/activities/%s" % activity_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["activities"].remove(activity_id)
    check("DELETE /api/activities/{id}", not CREATED["activities"], 204, 0.0,
          "activities removed")

    for tag_id in list(CREATED["tags"]):
        reply = call("DELETE", "/api/tags/%s" % tag_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["tags"].remove(tag_id)
    check("DELETE /api/tags/{id}", not CREATED["tags"], 204, 0.0, "tags removed")

    for stack_id in list(CREATED["stacks"]):
        reply = call("DELETE", "/api/stacks/%s" % stack_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["stacks"].remove(stack_id)
    check("DELETE /api/stacks/{id}", not CREATED["stacks"], 204, 0.0, "stacks removed")

    for person_id in list(CREATED["people"]):
        reply = call("DELETE", "/api/people/%s" % person_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["people"].remove(person_id)
    check("DELETE /api/people/{id}", not CREATED["people"], 204, 0.0, "people removed")

    for album_id in list(CREATED["albums"]):
        reply = call("DELETE", "/api/albums/%s" % album_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["albums"].remove(album_id)
    check("DELETE /api/albums/{id}", not CREATED["albums"], 204, 0.0, "albums removed")

    # The PIN is cleared on the success path; this is the safety net for a run
    # that failed while it was set. The reset always verifies the account
    # password, so it is sent here too, and 204 means the PIN was already gone.
    reply = json_call("DELETE", "/api/auth/pin-code",
                      {"password": PASSWORD}, token=token, timeout=25)
    check("DELETE /api/auth/pin-code (safety net)",
          reply.status in (200, 204), reply.status, reply.seconds,
          "no PIN left behind")

    for session_id in list(CREATED["sessions"]):
        reply = call("DELETE", "/api/sessions/%s" % session_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["sessions"].remove(session_id)
    check("DELETE /api/sessions/{id}", not CREATED["sessions"], 204, 0.0,
          "sessions removed")

    for key_id in list(CREATED["api_keys"]):
        reply = call("DELETE", "/api/api-keys/%s" % key_id, token=token, timeout=25)
        if reply.status in (200, 204):
            CREATED["api_keys"].remove(key_id)
    check("DELETE /api/api-keys/{id}", not CREATED["api_keys"], 204, 0.0,
          "API keys removed")

    uploaded = list(CREATED["assets"])
    if uploaded:
        reply = json_call("DELETE", "/api/assets",
                          {"ids": uploaded, "force": True}, token=token, timeout=90)
        removed = reply.status in (200, 204)
        check("DELETE /api/assets (force, %d ids)" % len(uploaded), removed,
              reply.status, reply.seconds,
              "hard-deleted" if removed else reply.text())
    else:
        check("DELETE /api/assets (force)", True, "SKIP", 0.0, "nothing uploaded")

    gone = 0
    for asset_id in uploaded:
        reply = call("GET", "/api/assets/%s" % asset_id, token=token, timeout=25)
        if reply.status == 404:
            gone += 1
    check("every uploaded asset is 404 after the purge", gone == len(uploaded),
          "404" if gone == len(uploaded) else "PRESENT", 0.0,
          "%d/%d hard-deleted" % (gone, len(uploaded)))

    if token:
        reply = json_call("POST", "/api/auth/logout", {}, token=token, timeout=25)
        check("POST /api/auth/logout", reply.status in (200, 204), reply.status,
              reply.seconds, "session closed")


# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------

def main():
    print("verify-all-live: %s" % BASE, flush=True)
    print("verify-all-live: scratch account %s, burst %d, upload budget %.1fs"
          % (EMAIL, BURST, MAX_UPLOAD), flush=True)
    if ADMIN_KEY:
        print("verify-all-live: primary-library read-only checks enabled", flush=True)
    else:
        print("verify-all-live: primary-library checks skipped (no admin key file)",
              flush=True)

    family_discovery()

    if not family_auth():
        return

    token = STATE["token"]
    primary = family_upload(token)
    family_avatars(token)
    family_collections(token, primary)
    family_v4_parity(token, primary)
    family_v4_auth_code(token)
    family_sync_search_live(token, primary)
    family_primary()


try:
    main()
except Exception as err:
    print("verify-all-live: unexpected failure: %s" % type(err).__name__,
          file=sys.stderr)
    STATE["failures"] += 1
finally:
    try:
        cleanup()
    except Exception as err:
        print("verify-all-live: cleanup failed: %s" % type(err).__name__,
              file=sys.stderr)
        STATE["failures"] += 1

rows = STATE["rows"]
print("", flush=True)
header = "%-58s | %-6s | %8s | %s" % ("CHECK", "STATUS", "MS", "DETAIL")
print(header, flush=True)
print("-" * max(100, len(header)), flush=True)
for name, status, seconds, detail, ok in rows:
    print("%-58s | %-6s | %8.1f | %s" % (name, status, seconds * 1000.0, detail),
          flush=True)
print("-" * max(100, len(header)), flush=True)
failed = len([row for row in rows if not row[4]])
print("verify-all-live: %d checks, %d failed" % (len(rows), failed), flush=True)
if failed:
    sys.exit(1)
PY
