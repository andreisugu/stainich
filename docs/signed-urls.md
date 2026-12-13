# Signed URL redirects

Stainich can hand the bytes of an original or a transcoded video to another HTTP
host instead of streaming them through itself. The host receives a short-lived
signed URL and serves the file; Stainich only issues a `302`.

This is optional. With no signing host configured, Stainich serves the bytes
itself (`proxy` mode), which is the default for a fresh install. Both modes are
supported, tested and usable on their own.

## Configuring it

```yaml
# Base URL of the signing host, without the sign path. The paths under it must
# map to the same files that webdav_base_url exposes.
stream_base_url: "https://media.example.com"
# Optional; used when the request comes from a private (RFC1918) address.
lan_stream_base_url: "https://media.lan.example.com"
# One line, no trailing newline required. Keep it 0600; it is never logged.
stream_secret_file: "/etc/stainich/stream.secret"
# Path prefix that is both signed and served. Default "/stream/".
stream_sign_path: "/media/"
# How long a signed URL stays valid. Default 21600 (6 hours).
stream_ttl_seconds: 21600
# auto: redirect when a signing host applies, otherwise proxy.
# redirect: require signing; answer 503 when it is not configured.
# proxy: never redirect, always stream through Stainich.
default_stream_mode: auto
```

A per-request override is available on the media endpoints: `?proxy=1` forces
Stainich to serve the bytes, `?proxy=0` forces a redirect.

The sign path may also be given without slashes (`media`); Stainich adds them.
If `stream_base_url` does not already end with the sign path, Stainich appends
it, so `https://media.example.com` + `/media/` produce
`https://media.example.com/media/...`. A base that already ends with the sign
path (the historical `.../stream`) is used as written.

## The message that is signed

```
message = stream_sign_path + escaped_path + "|" + exp
sig     = lowercase hex of HMAC-SHA256(secret, message)
```

* `stream_sign_path` is used verbatim, including both slashes (`/media/`).
* `escaped_path` is the file path relative to the WebDAV root, **percent-encoded
  per segment** the way Go's `url.PathEscape` does it: `A-Z a-z 0-9 - _ . ~` are
  kept, everything else becomes `%XX` with uppercase hex (UTF-8 bytes for
  non-ASCII). `/` stays a separator and is never escaped.
* `exp` is the expiry as Unix seconds in decimal, `now + stream_ttl_seconds`.
* The secret is the exact file contents with surrounding whitespace trimmed.
  Empty secret or empty `stream_base_url` disables signing.

The redirect sent to the client is:

```
<stream_base_url>/<escaped_path>?exp=<exp>&sig=<sig>
```

so the path the verifier sees is `<stream_sign_path><escaped_path>` byte for
byte — the same prefix, already included in the signed message.

### Worked example

Secret `example-stream-secret`, `stream_sign_path: /media/`, path
`photos/2026/summer trip.jpg`, `exp = 1767225600`:

```
message  /media/photos/2026/summer%20trip.jpg|1767225600
sig      ad14c904707ce20e6b6005ae8d31846ce514e1770253c716b27415bfef2e1b71
location https://media.example.com/media/photos/2026/summer%20trip.jpg?exp=1767225600&sig=ad14c904707ce20e6b6005ae8d31846ce514e1770253c716b27415bfef2e1b71
```

`internal/storage/webdav_test.go` pins this vector
(`TestSignedURLContractExample`), so an implementation that reproduces it is
compatible.

## What a verifier must do

1. Parse `exp` and `sig` from the query string; ignore unknown parameters.
2. Reject a non-numeric `exp` and any `exp` earlier than the current time.
3. Rebuild the message from the prefix, the **raw** (still percent-encoded) path
   suffix and `exp`, then compare digests in constant time. Do not decode before
   rebuilding the message, and do not re-encode either.
4. Reject `..` segments, backslashes, NUL bytes and any resolved path outside
   the configured document root. Reject symlinks that leave that root.
5. Serve `GET` and `HEAD`, answer `Range` with `206` and a correct
   `Content-Range`, and set `Content-Type` and `Content-Length` from the file.
6. Answer `403` for a bad, expired or tampered request, and never include the
   secret or the expected digest in an error response or a log line.
7. Be read-only. A verifier needs no write path at all.

A verifier only needs the shared secret and the prefix; it does not need to know
Stainich, and it does not have to be a separate daemon. It can be a handler in an
existing web server, a serverless function, or a small sidecar.

## Turning it off

Leave `stream_base_url` empty and Stainich proxies every byte itself. Set
`default_stream_mode: proxy` to make that explicit and to answer `503` instead
of redirecting when signing is requested but unavailable. No other part of
Stainich depends on a signing host.

## Reference adapter

`contrib/router-lighttpd/` contains one optional example verifier: a Lua script
for lighttpd's `mod_magnet`, with a config snippet and deployment notes. It is a
reference for the contract above, not a requirement, and Stainich has no build or
runtime dependency on it.
