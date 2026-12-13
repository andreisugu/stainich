# Security policy

Stainich is pre-release. There is no tagged version and no supported release
branch; security fixes land on `main` only, and no backports are promised.

## Reporting a vulnerability

Do not open a public issue for a vulnerability.

Use GitHub's private vulnerability reporting on the repository: **Security** tab
-> **Report a vulnerability**. That advisory stays private until a fix is
prepared, and it is the preferred channel.

If private reporting is unavailable, open an issue that asks for a private
contact route and contains no details: no reproduction steps, no affected host,
no version string. The maintainer will move the conversation somewhere private.

A useful report includes:

- the commit or version reported by `stainich version`, and the platform;
- the configuration keys involved, with hosts, users and secrets redacted;
- the request or command sequence that reproduces it, and the observed versus
  expected result;
- whether the attacker needs an account, a shared link or only network access.

Expect a best-effort response. There is no SLA, no bounty and no CVE process
yet. Once a fix exists, the advisory is published with credit unless you ask
otherwise.

## Scope

In scope: the Go code in this tree - authentication and session handling, API
key and shared-link authorization, path handling in the WebDAV client and the
signed-URL builder, the scanner and importer parsers, and the release guard.

Out of scope: vulnerabilities in the Immich mobile app, your WebDAV server,
your reverse proxy or TLS stack, and findings that require an already-compromised
host or database file. Report those upstream.

## Hardening checklist

The defaults are conservative, but most of the security posture is deployment.

**Network exposure**

- `listen_addr` defaults to `127.0.0.1:2283`. Keep it on loopback unless a
  reverse proxy fronts it; Stainich does not terminate TLS.
- Terminate TLS in the proxy, redirect plain HTTP, and set a request body limit
  at least as large as your largest video. Stainich streams uploads and
  downloads with no write timeout by design, so the proxy is the place to bound
  slow clients and idle connections.
- Do not expose the API on a public interface without TLS: bearer tokens, API
  keys and session cookies travel in headers.

**Secrets and files**

- `secrets_file` and `stream_secret_file` must be `0600`, owned by the service
  user, and outside the repository. Stainich does not log their contents, but it
  cannot protect a world-readable file.
- Generate the stream secret from at least 16 random bytes. Anyone holding it
  can mint URLs that your verifier accepts until they expire.
- `data_dir` holds the SQLite database, which contains password hashes, session
  and API-key hashes, and live shared-link keys (stored so a link can be looked
  up by value). Restrict the directory to the service user (`0750` is enough)
  and encrypt backups at rest.
- Keep the WebDAV credentials scoped to the trees Stainich needs. Stainich trusts
  that host completely: it is the source of truth for every byte it serves.

**Authorization**

- Mark imported, archival or third-party trees `read_only: true`. Every write
  path goes through one guard and answers `403` naming the library; a read-only
  library also refuses permanent deletes of its originals.
- Issue one API key per device and revoke keys you no longer use. Prefer API
  keys over sharing an account password.
- Shared links are bearer capabilities: anyone with the URL gets the album or
  asset until the link expires or is deleted. Set the shortest expiry that
  works, and delete links you no longer need.
- Remove users you no longer trust. Deleting an account does not delete its
  media; decide separately what should happen to the files.

**Signed redirects**

- A signed URL is valid until its `exp`, for anyone who has it. Shorter
  `stream_ttl_seconds` narrows that window; `proxy` mode keeps every byte behind
  authenticated requests.
- The verifier must compare digests in constant time, reject `..`, backslashes,
  NUL bytes and paths outside its document root, and never log the secret or the
  expected digest. `docs/signed-urls.md` lists the full contract.

**Process**

- Run as an unprivileged user with `NoNewPrivileges=true`,
  `ProtectSystem=strict`, `ProtectHome=true` and a `MemoryMax` cap. The README
  has a unit you can start from.
- Keep one process per database file. Two Stainich instances on the same SQLite
  file are unsupported and unsafe, not just slow.
- Back up with `stainich backup` (a consistent `VACUUM INTO` snapshot), store
  copies off the host, and test a restore before you need one.
