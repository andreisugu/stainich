# Optional adapter: signed URLs on lighttpd

This directory is **one example** of a signed-URL verifier, for hosts that
already run [lighttpd](https://www.lighttpd.net/) with `mod_magnet`. It
implements the contract in [`docs/signed-urls.md`](../../docs/signed-urls.md)
in about 150 lines of Lua, with no daemon, no package and no write access.

Stainich does not depend on it: the default build, the default config and the
main documentation assume nothing about the host that serves the bytes. The
built-in proxy mode works with no signer at all. Anything that can validate the
HMAC - nginx `secure_link`, a `http.server` handler, a Cloudflare Worker - is
equally valid.

## What it does

* Validates `exp` and `sig` from the query string against the raw request path.
* Rejects expired, tampered, traversal and symlinked requests with `403`.
* Serves only regular files under lighttpd's `server.document-root`, read-only.
* Leaves `Range` (`206`), `HEAD`, `Content-Type`, `Content-Length` and `ETag`
  to `mod_staticfile`, so video seeking behaves like any static file.

## Install

1. Copy the handler and make the secret available (never commit it):

   ```sh
   install -m 0755 stainich-stream.lua /etc/lighttpd/stainich-stream.lua
   umask 077 && head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > /etc/lighttpd/stainich-stream.secret
   echo >> /etc/lighttpd/stainich-stream.secret
   ```

   The script reads that file by default; `STAINICH_STREAM_SECRET_FILE`
   overrides the path. Keep it at least 16 bytes and identical to Stainich's
   `stream_secret_file`.

2. Add the block from `lighttpd-stainich-stream.conf` to `lighttpd.conf`. If the
   rest of the site uses Basic auth, exclude the prefix from it - the signature
   is the authorization.

3. Test the configuration, then apply it:

   ```sh
   lighttpd -tt -f /etc/lighttpd/lighttpd.conf
   ```

   lighttpd has no config reload. Under OpenWrt's procd, `/etc/init.d/lighttpd
   reload` is a no-op (the init script defines no `reload_service`), so use
   `restart` and expect a sub-second gap. On a plain install `systemctl reload`
   works only if the unit sends `SIGUSR1`, which is lighttpd's graceful restart;
   `systemctl restart` is the fallback. Keep a timestamped copy of
   `lighttpd.conf` so a bad change is one restore away.

4. Point Stainich at it and restart Stainich:

   ```yaml
   stream_base_url: "https://media.example.com"   # the prefix is appended
   stream_sign_path: "/stainich-stream/"
   stream_secret_file: "/etc/stainich/stream.secret"
   ```

`PREFIX` at the top of the script must equal `stream_sign_path` and the
`$HTTP["url"]` conditional. The script takes the document root from lighttpd
itself (`physical.doc-root`), so there is no second copy of that path.

## Verify

```sh
# A 302 from Stainich, followed to this host:
curl -sS -o /tmp/x -w '%{http_code} %{size_download}\n' -L \
  -H "Authorization: Bearer $STAINICH_TOKEN" \
  "https://photos.example.com/api/assets/$ASSET_ID/original"

# Same bytes as the file itself:
sha256sum /tmp/x "$DOCROOT/$REL_PATH"

# Range:
curl -sS -D- -o /tmp/part -H 'Range: bytes=0-1023' "$SIGNED_URL" | head -1   # 206

# Expired, tampered, traversal:
curl -s -o /dev/null -w '%{http_code}\n' "$SIGNED_URL_WITH_OLD_EXP"   # 403
curl -s -o /dev/null -w '%{http_code}\n' "$SIGNED_URL_CHANGED_PATH"  # 403
curl -s -o /dev/null -w '%{http_code}\n' "$SIGNED_URL_FOR_../.."     # 403
```

## Limits

* A secret read is one `open` per request; the script does not cache it across
  requests because `mod_magnet` runs each request in a fresh Lua state. If that
  shows up in profiling, a vhost-level cache is the place to add it.
* The symlink check costs one `readlink` per path component. It is skipped
  automatically on lighttpd builds without `lighty.c.readlink`.
* Filenames containing `..` are refused, since that check is deliberately
  conservative.
* No `If-Range` validation of its own; `mod_staticfile` handles the header.
* Tested against lighttpd 1.4.85 on OpenWrt (aarch64). `lighty.stat` and
  `lighty.c.readlink` are used when present and skipped when absent.
