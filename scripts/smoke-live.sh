#!/usr/bin/env bash
#
# smoke-live.sh - the live end-to-end check of the mobile upload path.
#
# A phone backing up a first batch does not post one file: it posts several in
# parallel, right after a sync stream, and it keeps a request open only as long as
# its own timeout allows. This script walks the same path against a running server
# and fails on a wrong status or on a breach of the latency budget, so an upload
# regression is caught here instead of on a phone that retries forever.
#
# It speaks HTTP to the server and nothing else. Nothing about the deployment is
# baked in: the URL, the account and the password all come from the environment,
# and the password is never printed, logged or echoed.
#
# Environment:
#   STAINICH_URL             required  base URL of the server to test
#   STAINICH_TEST_EMAIL      required  a dedicated, non-admin scratch account
#   STAINICH_TEST_PASS       required  its password, or ...
#   STAINICH_TEST_PASS_FILE  required  a file (mode 0600) holding the password
#   STAINICH_BURST           optional  parallel uploads in the burst (default 4)
#   STAINICH_MAX_UPLOAD_SEC  optional  per-upload latency budget (default 10)
#
# Exit status: 0 when every step passed, 1 on any failure or latency breach, 2
# when the environment is incomplete. Every asset the run creates is deleted in a
# finally block, so even a failing run leaves the library as it found it.

set -euo pipefail

die() {
	printf 'smoke-live: %s\n' "$*" >&2
	exit 2
}

[ -n "${STAINICH_URL:-}" ] || die "STAINICH_URL is required"
[ -n "${STAINICH_TEST_EMAIL:-}" ] || die "STAINICH_TEST_EMAIL is required"
if [ -z "${STAINICH_TEST_PASS:-}" ]; then
	[ -n "${STAINICH_TEST_PASS_FILE:-}" ] || die "set STAINICH_TEST_PASS or STAINICH_TEST_PASS_FILE"
	[ -r "${STAINICH_TEST_PASS_FILE}" ] || die "STAINICH_TEST_PASS_FILE is not readable"
fi
command -v python3 >/dev/null 2>&1 || die "python3 is required"

export STAINICH_URL="${STAINICH_URL%/}"
export STAINICH_BURST="${STAINICH_BURST:-4}"
export STAINICH_MAX_UPLOAD_SEC="${STAINICH_MAX_UPLOAD_SEC:-10}"

exec python3 - <<'PY'
import base64
import hashlib
import http.client
import json
import os
import secrets
import ssl
import sys
import threading
import time
import urllib.parse

BASE = os.environ["STAINICH_URL"]
EMAIL = os.environ["STAINICH_TEST_EMAIL"]
BURST = max(1, int(os.environ.get("STAINICH_BURST") or 4))
MAX_UPLOAD = float(os.environ.get("STAINICH_MAX_UPLOAD_SEC") or 10)

if os.environ.get("STAINICH_TEST_PASS"):
	PASSWORD = os.environ["STAINICH_TEST_PASS"]
else:
	with open(os.environ["STAINICH_TEST_PASS_FILE"], "r", encoding="utf-8") as handle:
		PASSWORD = handle.read().strip()

PARSED = urllib.parse.urlsplit(BASE)
SECURE = PARSED.scheme == "https"
ORIGIN = "%s://%s" % (PARSED.scheme, PARSED.netloc)

# The edge in front of the server answers 1010 to a request whose User-Agent is
# the Python default, so the script identifies itself the way the mobile client
# does. Origin is part of the same contract: the API is same-origin only.
USER_AGENT = (
	"Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 "
	"(KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36"
)

# Immich v3.4.2 sync entity types. The stream is asked for every type the server
# knows, which is the request the mobile client makes after an install.
SYNC_TYPES = [
	"AuthUsersV1", "AuthUsersV2", "UsersV1", "PartnersV1",
	"AssetsV1", "AssetsV2", "StacksV1",
	"PartnerAssetsV1", "PartnerAssetsV2", "PartnerStacksV1",
	"AlbumAssetsV1", "AlbumAssetsV2", "AlbumsV1", "AlbumsV2",
	"AlbumUsersV1", "AlbumToAssetsV1", "AssetExifsV1", "AlbumAssetExifsV1",
	"AssetOcrV1", "PartnerAssetExifsV1",
	"MemoriesV1", "MemoriesV2", "MemoryToAssetsV1", "MemoryToAssetsV2",
	"PeopleV1", "AssetFacesV1", "AssetFacesV2", "AssetFacesV3",
	"UserMetadataV1", "AssetMetadataV1", "AssetEditsV1",
]

# A tiny valid baseline JPEG. Every upload gets a COM segment appended with a
# random payload, which keeps the bytes valid and makes their checksum unique, so
# the server can never answer "duplicate" to a run of this script.
JPEG_B64 = (
	"/9j/2wCEAAUDBAQEAwUEBAQFBQUGBwwIBwcHBw8LCwkMEQ8SEhEPERETFhwXExQaFRERGCEYGh0dHx8fExciJCIeJBweHx4BBQUFBwYHDggIDh4UERQeHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHv/AABEIADAAQAMBIgACEQEDEQH/xAGiAAABBQEBAQEBAQAAAAAAAAAAAQIDBAUGBwgJCgsQAAIBAwMCBAMFBQQEAAABfQECAwAEEQUSITFBBhNRYQcicRQygZGhCCNCscEVUtHwJDNicoIJChYXGBkaJSYnKCkqNDU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6g4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2drh4uPk5ebn6Onq8fLz9PX29/j5+gEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoLEQACAQIEBAMEBwUEBAABAncAAQIDEQQFITEGEkFRB2FxEyIygQgUQpGhscEJIzNS8BVictEKFiQ04SXxFxgZGiYnKCkqNTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqCg4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2dri4+Tl5ufo6ery8/T19vf4+fr/2gAMAwEAAhEDEQA/APmGCy6cVfgsvataCy9q0ILLpxX6XVxh5uAx+2pkQWXTir8Fl7VrwWXtV+Cy6cV51XGH2eAx+2pkwWXtV+Cy6cVrQWXTitCCy9q82rjD7TAY/bUyYLL2q/BZdOK1oLLpxV+Cy9q86rjD7PAY/bU86gsunFX4LL2rWgsvatCCy6cV01cYfxhgMfsZEFl04rQgsvataCy9qvwWXTivOq4w+zwGP2MmCy9qvwWXTiteCy6cVfgsvavOq4w+zwGP2MmCy9qvwWXTitaCy6cVoQWXtXm1cYfZ4DH7HnMFl04q/BZe1a8Fl7VfgsunFdVXGH8YYDH7amTBZdOKvwWXtWtBZe1aEFl04rzquMPs8Bj9tTIgsvar8Fl04rXgsvar8Fl7V5tXGH2eAx+2pkwWXtV+Cy6cVrQWXTitCCy9q86rjD7TAY/bU//Z"
)


def unique_jpeg(tag):
	"""One valid JPEG whose bytes no earlier run has produced."""
	payload = ("smoke-live %s %s" % (tag, secrets.token_hex(12))).encode()
	segment = b"\xff\xfe" + (len(payload) + 2).to_bytes(2, "big") + payload
	raw = base64.b64decode(JPEG_B64)
	return raw[:2] + segment + raw[2:]


class Reply:
	def __init__(self, status, body, seconds, error=None):
		self.status = status
		self.body = body
		self.seconds = seconds
		self.error = error

	def json(self):
		try:
			return json.loads(self.body.decode("utf-8"))
		except Exception:
			return {}

	def text(self, limit=80):
		return self.body[:limit].decode("utf-8", "replace")


def connect(timeout):
	if SECURE:
		return http.client.HTTPSConnection(
			PARSED.hostname, PARSED.port or 443, timeout=timeout,
			context=ssl.create_default_context())
	return http.client.HTTPConnection(PARSED.hostname, PARSED.port or 80, timeout=timeout)


def call(method, path, body=None, headers=None, token=None, timeout=60):
	"""One request, measured from connect to the response headers."""
	started = time.monotonic()
	connection = None
	try:
		wanted = {
			"User-Agent": USER_AGENT,
			"Accept": "application/json",
			"Origin": ORIGIN,
			"Referer": BASE + "/",
		}
		if token:
			wanted["Authorization"] = "Bearer " + token
		if headers:
			wanted.update(headers)
		connection = connect(timeout)
		connection.request(method, path, body=body, headers=wanted)
		response = connection.getresponse()
		seconds = time.monotonic() - started
		return Reply(response.status, response.read(), seconds)
	except Exception as err:  # a transport failure is a failed step, not a crash
		return Reply(0, b"", time.monotonic() - started, "%s: %s" % (type(err).__name__, err))
	finally:
		if connection is not None:
			connection.close()


def sync_stream(path, payload, token, deadline_seconds):
	"""POST the sync request and read until SyncCompleteV1, the deadline or a cap."""
	started = time.monotonic()
	connection = None
	try:
		connection = connect(deadline_seconds)
		connection.request("POST", path, body=payload, headers={
			"User-Agent": USER_AGENT,
			"Accept": "application/json",
			"Content-Type": "application/json",
			"Origin": ORIGIN,
			"Referer": BASE + "/",
			"Authorization": "Bearer " + token,
		})
		response = connection.getresponse()
		reply = Reply(response.status, b"", time.monotonic() - started)
		reply.complete = False
		reply.lines = 0
		if response.status != 200:
			reply.body = response.read()
			return reply
		read = 0
		while read < (8 << 20):
			line = response.readline()
			if not line:
				break
			read += len(line)
			if not line.strip():
				continue
			reply.lines += 1
			if b"SyncCompleteV1" in line:
				reply.complete = True
				break
			if time.monotonic() - started > deadline_seconds:
				break
		return reply
	except Exception as err:
		return Reply(0, b"", time.monotonic() - started, "%s: %s" % (type(err).__name__, err))
	finally:
		if connection is not None:
			connection.close()


def multipart(fields, filename, data, mime="image/jpeg"):
	boundary = "----smokelive" + secrets.token_hex(12)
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


STATE = {"failures": 0, "uploaded": [], "token": None}


def record(step, status, seconds, note, ok):
	STATE["rows"].append((step, status, seconds, note, ok))
	if not ok:
		STATE["failures"] += 1
	print("  %-34s %-5s %9.1f ms  %s" % (step, status, seconds * 1000.0, note), flush=True)
	return ok


def post_asset(token, name, fields, data, timeout):
	payload, content_type = multipart(fields, name, data)
	return call("POST", "/api/assets", body=payload,
		headers={"Content-Type": content_type}, token=token, timeout=timeout)


def main():
	run = secrets.token_hex(4)
	device_id = "smoke-live-" + run
	stamp = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())
	timeout = MAX_UPLOAD + 20

	print("smoke-live: %s (burst %d, upload budget %.1fs)" % (BASE, BURST, MAX_UPLOAD), flush=True)
	print("", flush=True)

	# 1. Liveness.
	reply = call("GET", "/api/server/ping", timeout=15)
	ok = reply.status == 200 and reply.json().get("res") == "pong" and reply.seconds < 2.0
	record("GET /api/server/ping", reply.status, reply.seconds,
		"pong" if ok else (reply.error or reply.text()), ok)

	reply = call("GET", "/api/server/version", timeout=15)
	level = reply.json().get("featureLevel")
	ok = reply.status == 200 and isinstance(level, int) and level >= 2
	record("GET /api/server/version", reply.status, reply.seconds,
		"featureLevel=%s" % level if ok else (reply.error or "no featureLevel >= 2"), ok)

	# 2. Login. The token stays in this process.
	reply = call("POST", "/api/auth/login",
		body=json.dumps({"email": EMAIL, "password": PASSWORD}).encode(),
		headers={"Content-Type": "application/json"}, timeout=30)
	body = reply.json()
	token = body.get("accessToken") or body.get("access_token") or ""
	STATE["token"] = token
	ok = reply.status in (200, 201) and bool(token) and reply.seconds < 3.0
	record("POST /api/auth/login", reply.status, reply.seconds,
		"session opened" if ok else (reply.error or "no access token"), ok)
	if not token:
		return

	# 3. The sync stream the mobile client opens before it uploads anything.
	reply = sync_stream("/api/sync/stream",
		json.dumps({"reset": False, "types": SYNC_TYPES}).encode(), token, 20.0)
	ok = (reply.status == 200 and getattr(reply, "complete", False)
		and reply.seconds < 3.0)
	record("POST /api/sync/stream (%d types)" % len(SYNC_TYPES), reply.status, reply.seconds,
		"%d lines, SyncCompleteV1 %s" % (getattr(reply, "lines", 0),
			"received" if getattr(reply, "complete", False) else "MISSING"), ok)

	# 4. One upload, posted the way the phone posts it.
	data = unique_jpeg("single")
	reply = post_asset(token, "smoke-%s-single.jpg" % run, {
		"deviceAssetId": device_id + "-single",
		"deviceId": device_id,
		"fileCreatedAt": stamp,
		"fileModifiedAt": stamp,
	}, data, timeout)
	body = reply.json()
	asset_id = body.get("id") or ""
	if asset_id:
		STATE["uploaded"].append(asset_id)
	ok = reply.status == 201 and bool(asset_id) and reply.seconds < MAX_UPLOAD
	record("POST /api/assets (single)", reply.status, reply.seconds,
		"%d bytes, id %s" % (len(data), asset_id[:8]) if asset_id
		else (reply.error or reply.text()), ok)

	if asset_id:
		# 5. Both derivations of that upload: the tile the grid draws, and the
		#    bytes the phone asked for. ?proxy=1 keeps the original on this origin
		#    instead of redirecting to the streaming host, so the checksum is the
		#    server's own answer rather than another server's.
		reply = call("GET", "/api/assets/%s/thumbnail" % asset_id, token=token, timeout=60)
		ok = reply.status == 200 and len(reply.body) > 2 and reply.body[:2] == b"\xff\xd8"
		record("GET /api/assets/{id}/thumbnail", reply.status, reply.seconds,
			"%d byte JPEG" % len(reply.body) if ok else (reply.error or "not a JPEG"), ok)

		reply = call("GET", "/api/assets/%s/original?proxy=1" % asset_id, token=token, timeout=120)
		ok = reply.status == 200 and hashlib.sha256(reply.body).hexdigest() == hashlib.sha256(data).hexdigest()
		record("GET /api/assets/{id}/original", reply.status, reply.seconds,
			"sha256 %s" % ("matches the upload" if ok else "MISMATCH"), ok)

	# 6. The burst. A phone's first batch is parallel, and the server must not turn
	#    four uploads into one queue that times out.
	results = []
	lock = threading.Lock()

	def one(index):
		photo = unique_jpeg("burst-%d" % index)
		reply = post_asset(token, "smoke-%s-burst-%d.jpg" % (run, index), {
			"deviceAssetId": "%s-burst-%d" % (device_id, index),
			"deviceId": device_id,
			"fileCreatedAt": stamp,
			"fileModifiedAt": stamp,
		}, photo, timeout)
		with lock:
			results.append((index, reply.status, reply.seconds, reply.json().get("id") or "",
				reply.error or reply.text(60)))

	threads = [threading.Thread(target=one, args=(index,)) for index in range(BURST)]
	started = time.monotonic()
	for thread in threads:
		thread.start()
	for thread in threads:
		thread.join()
	wall = time.monotonic() - started
	for entry in results:
		if entry[3]:
			STATE["uploaded"].append(entry[3])
	slowest = max((entry[2] for entry in results), default=0.0)
	created = len([entry for entry in results if entry[1] == 201 and entry[3]])
	bad = [entry for entry in results if not (entry[1] == 201 and entry[3] and entry[2] < MAX_UPLOAD)]
	note = "%d/%d created, slowest %.1f ms, wall %.1f ms" % (
		created, BURST, slowest * 1000.0, wall * 1000.0)
	if bad:
		note += " | " + "; ".join("#%d %s %s" % (entry[0], entry[1], entry[4]) for entry in bad)
	record("POST /api/assets (burst x%d)" % BURST, 201 if not bad else "FAIL", slowest, note, not bad)


def cleanup():
	"""Delete what the run created, then prove it is gone. Never raises."""
	uploaded, token = STATE["uploaded"], STATE["token"]
	if uploaded and token:
		reply = call("DELETE", "/api/assets",
			body=json.dumps({"ids": uploaded, "force": True}).encode(),
			headers={"Content-Type": "application/json"}, token=token, timeout=60)
		ok = reply.status in (200, 204)
		record("DELETE /api/assets (%d ids)" % len(uploaded), reply.status, reply.seconds,
			"removed" if ok else (reply.error or reply.text()), ok)
		gone = 0
		for asset_id in uploaded:
			reply = call("GET", "/api/assets/%s" % asset_id, token=token, timeout=30)
			if reply.status == 404:
				gone += 1
		ok = gone == len(uploaded)
		record("GET /api/assets/{id} (all gone)", "404" if ok else "PRESENT", 0.0,
			"%d/%d hard-deleted" % (gone, len(uploaded)), ok)
	elif uploaded:
		record("cleanup", "SKIP", 0.0, "%d assets left behind: no session" % len(uploaded), False)

	if token:
		reply = call("POST", "/api/auth/logout", body=b"{}",
			headers={"Content-Type": "application/json"}, token=token, timeout=30)
		ok = reply.status in (200, 204)
		record("POST /api/auth/logout", reply.status, reply.seconds,
			"session closed" if ok else (reply.error or ""), ok)


STATE["rows"] = []
try:
	main()
except Exception as err:
	print("smoke-live: unexpected failure: %s: %s" % (type(err).__name__, err), file=sys.stderr)
	STATE["failures"] += 1
finally:
	try:
		cleanup()
	except Exception as err:
		print("smoke-live: cleanup failed: %s: %s" % (type(err).__name__, err), file=sys.stderr)
		STATE["failures"] += 1

rows = STATE["rows"]
print("", flush=True)
print("%-4s %-34s %-5s %10s  %s" % ("", "STEP", "HTTP", "LATENCY", "RESULT"), flush=True)
print("-" * 96, flush=True)
for step, status, seconds, note, ok in rows:
	print("%-4s %-34s %-5s %8.1f ms  %s%s" % (
		"ok" if ok else "FAIL", step, status, seconds * 1000.0,
		note, "" if ok else "   <<<"), flush=True)
print("-" * 96, flush=True)
failed = len([row for row in rows if not row[4]])
if failed:
	print("smoke-live: %d of %d steps FAILED" % (failed, len(rows)), file=sys.stderr, flush=True)
	sys.exit(1)
print("smoke-live: all %d steps passed" % len(rows), flush=True)
PY
