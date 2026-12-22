# Configuration reference

Stainich is configured three ways, and they layer in a fixed order:

1. **Built-in defaults** — every key has one (see [`config.example.yml`](../config.example.yml)).
2. **`config.yml`** — a YAML file (`--config`, default `/etc/stainich/config.yml`).
3. **`secrets.yml`** — a 0600 file with credentials (`secrets_file` in the config).
4. **`STAINICH_*` environment variables** — they win over both files.

When no config file exists and `STAINICH_STORAGE_PATH` or `STAINICH_WEBDAV_BASE_URL`
is set, the defaults plus the environment are a **complete configuration** — a
container or a one-off boot needs no file at all. `public_url` falls back to
`http://<listen_addr>` in that case.

Secrets never belong in `config.yml`: WebDAV credentials, the OAuth client
secret and the SMTP password live in the 0600 `secrets_file` (or in
environment variables / Docker secrets).

## CLI reference

```
stainich serve          [--config /etc/stainich/config.yml] [--secrets /etc/stainich/secrets.yml]
stainich scan           [--config ...] [--secrets ...] [--force]
stainich import-immich  [--config ...] --file /path/to/dump.sql.gz [--database immich] [--dry-run]
stainich import-immich  [--config ...] --file -          # stream .sql/.sql.gz from stdin
stainich user add       [--config ...] --email ... --name ... --password ... [--admin] [--storage-label ...]
stainich user passwd    [--config ...] --email ... --password ...
stainich user list      [--config ...]
stainich apikey add     [--config ...] --email ... --name ...
stainich import-ml      [--config ...] --kind clip --file /path/to/smart_search.csv.gz [--replace]
stainich clip-index     [--config ...] [--buckets N] [--quiet]
stainich clip-graph     [--config ...] [--m N] [--ef-construction N] [--quiet]
stainich backup         [--config ...] [--secrets ...] [--out /path/or/webdav/path]
stainich migrate        [--config ...]
stainich geodata-update [--config ... | --data-dir ...] [--dataset cities500|cities5000]
stainich geodata-backfill [--config ... | --data-dir ...] [--batch N] [--limit N] [--dry-run]
stainich find-duplicates [--config ... | --data-dir ...] [--hamming 6] [--clip-cosine 0.97] [--hash-cache]
stainich restore        [--config ... | --data-dir ...] [--file /path/to/backup[.gz]]
stainich apply-staged-restore [--data-dir ... | --config ...]
stainich healthcheck    [--url http://127.0.0.1:2283/health]
stainich version
```

- `serve` runs the HTTP server, the scanner loop and graceful shutdown.
- `scan` walks the configured libraries once and prints a JSON summary.
  `--force` re-reads files that look unchanged. Run it only while `serve` is
  stopped, never alongside it; trigger a scan on a running server with
  `POST /api/stainich/scan` from an authenticated session instead.
- `import-immich` reads a plain Immich `pg_dump` or a `pg_dumpall` cluster dump
  (importing only the Immich database section), gzipped or not, or `-` for
  stdin. It maps Immich's library paths onto your configured prefixes and keeps
  existing bcrypt password hashes usable. `--dry-run` parses and counts without
  writing.
- `user` and `apikey` manage accounts and API keys without HTTP; useful for
  bootstrap and recovery. The first account created through the web UI setup
  screen becomes the administrator.
- `import-ml`, `clip-index` and `clip-graph` maintain the optional smart-search
  index produced by an offloaded CLIP worker (see `docs/search.md` and
  `docs/ml-parity.md`): `import-ml` loads a worker's `smart_search.csv.gz`
  export, `clip-index` quantises embeddings into k-means buckets, and
  `clip-graph` builds the HNSW graph used by `/api/search/smart`.
- `backup` takes a consistent SQLite snapshot (`VACUUM INTO`), gzips it, and
  writes it locally or uploads it to the WebDAV backup path.
- `migrate` opens the database, applies the schema statements and exits. Use it
  to check a config and a data directory before starting the service.
- `geodata-update` downloads the public GeoNames dump and builds
  `<data_dir>/geodata.db`, the offline reverse geocoder. `--dataset cities5000`
  trades village coverage for half the file. The build writes to a temporary
  file and renames it into place, so a running server keeps answering from the
  old dataset until the swap. `serve` and `scan` use the file when it exists and
  skip reverse geocoding when it does not; there is nothing to enable in
  `config.yml`.
- `geodata-backfill` names the geotagged assets that have no city yet: it walks
  `asset_exif` in chunks, resolves each coordinate and writes `city`/`state`/
  `country` back, which the `asset_city_counts` triggers fold into the place
  browser immediately. Interrupting it is safe; the rows already written stay
  written. `--dry-run` reports the counts without writing.
- `find-duplicates` runs perceptual near-duplicate detection over a library that
  already exists: it hashes the 250px thumbnails the cache holds (never the
  originals, so a big library costs no storage reads), then groups the pictures
  whose 64-bit difference hashes are within `--hamming` bits and the ones whose
  CLIP embeddings in the same k-means bucket score at least `--clip-cosine`.
  The groups are what `GET /api/duplicates` lists afterwards. `--hash-cache=false`
  skips the hashing pass, and a picture with no cached thumbnail stays unhashed
  until something renders it. Interrupting it is safe; the hashes already stored
  are kept.
- `restore` swaps a backup into place with the service stopped: it verifies the
  file, keeps the outgoing database as `restore-backup-<time>.db`, clears
  maintenance mode in the restored copy and exits. Without `--file` it takes the
  newest dump in `<data_dir>/backups`; gzipped dumps are accepted.
- `apply-staged-restore` is what the systemd unit runs before `ExecStart`. It
  applies `restore-pending.json`, which `POST /api/admin/database-restore`
  writes, and exits non-zero if anything is wrong so the service never starts on
  a half-applied database. With no marker armed it does nothing.
- `healthcheck` GETs `--url` (default `$STAINICH_HEALTHCHECK_URL` or
  `http://127.0.0.1:2283/health`) with a 3-second timeout and exits `0` only on
  HTTP 200. A scratch or alpine image needs neither `curl` nor `wget` for its
  `HEALTHCHECK`.

There is no separate config-validate subcommand; an unreadable or malformed
file fails `serve` and the other commands at startup, with the path named.

## `STAINICH_*` environment variables

Every key in `config.yml` can also be set — and overridden — through a
`STAINICH_*` environment variable. The environment wins over both `config.yml`
and `secrets.yml`.

| Variable | Config key | Notes |
| --- | --- | --- |
| `STAINICH_LISTEN_ADDR` | `listen_addr` | Default `127.0.0.1:2283` |
| `STAINICH_PUBLIC_URL` | `public_url` | Falls back to `http://<listen_addr>` |
| `STAINICH_DATA_DIR` | `data_dir` | SQLite, thumbnails, avatars |
| `STAINICH_STORAGE_PATH` | `storage_path` | Local-directory backend |
| `STAINICH_WEBDAV_BASE_URL` | `webdav_base_url` | WebDAV backend |
| `STAINICH_WEBDAV_USER` | `webdav_user` | |
| `STAINICH_WEBDAV_PASS` | `webdav_pass` | Secret; accepts `_FILE` |
| `STAINICH_TRUSTED_PROXIES` | `trusted_proxies` | Comma-separated |
| `STAINICH_ALLOWED_ORIGINS` | `allowed_origins` | Comma-separated |
| `STAINICH_SCAN_INTERVAL_MIN` | `scan_interval_min` | Integer |
| `STAINICH_METRICS_ENABLED` | `metrics_enabled` | Boolean; see metrics below |
| `STAINICH_SIDECAR_WRITE_BACK` | `sidecar_write_back` | Boolean |
| `STAINICH_OAUTH_ENABLED` | `oauth.enabled` | Boolean |
| `STAINICH_OAUTH_ISSUER_URL` | `oauth.issuer_url` | |
| `STAINICH_OAUTH_CLIENT_ID` | `oauth.client_id` | |
| `STAINICH_OAUTH_CLIENT_SECRET` | `oauth.client_secret` | Secret; accepts `_FILE` |
| `STAINICH_OAUTH_SCOPE` | `oauth.scope` | |
| `STAINICH_OAUTH_BUTTON_TEXT` | `oauth.button_text` | |
| `STAINICH_OAUTH_AUTO_REGISTER` | `oauth.auto_register` | Boolean |
| `STAINICH_OAUTH_AUTO_LAUNCH` | `oauth.auto_launch` | Boolean |
| `STAINICH_SMTP_ENABLED` | `smtp.enabled` | Boolean |
| `STAINICH_SMTP_HOST` | `smtp.host` | |
| `STAINICH_SMTP_PORT` | `smtp.port` | Integer |
| `STAINICH_SMTP_FROM` | `smtp.from` | |
| `STAINICH_SMTP_USER` | `smtp.username` | |
| `STAINICH_SMTP_PASS` | `smtp.password` | Secret; accepts `_FILE` |
| `STAINICH_SMTP_IGNORE_CERT` | `smtp.ignore_cert` | Boolean |

**Docker Secrets.** Every secret variable also accepts a `*_FILE` companion —
`STAINICH_WEBDAV_PASS_FILE`, `STAINICH_OAUTH_CLIENT_SECRET_FILE`,
`STAINICH_SMTP_PASS_FILE` — that reads the value from that file with trailing
CR/LF trimmed, the way Docker secrets are mounted. Setting both the variable
and its `_FILE` companion is a startup error; so is an unreadable file. Neither
error message ever contains the secret value.

Booleans accept `1/true/yes/on` and `0/false/no/off`, case-insensitive; any
other value — including an empty one — is a startup error naming the variable.
For plain strings and lists a present but empty value clears the field, which is
how an environment switches a file-configured deployment from `webdav_base_url`
to `storage_path` (set the other one to empty).

## `config.example.yml`

[`config.example.yml`](../config.example.yml) is the reference for every file
key, with its default and a comment. Its sections:

- **HTTP** — `listen_addr` (loopback by default), `public_url`, `server_name`,
  `trusted_proxies`, `allowed_origins`, `metrics_enabled`.
- **OpenID Connect (optional)** — `oauth.*`: issuer, client id, scope, button
  text, `auto_register`, `auto_launch`. The client secret lives in the secrets
  file, not here. Register `public_url` + `/login` and
  `app.immich:///oauth-callback` with the provider.
- **SMTP (optional)** — `smtp.*`: host, port (587 submission, 465 implicit TLS),
  username, `from`, `ignore_cert`. The password lives in the secrets file.
- **Storage** — `data_dir`, `secrets_file`, and exactly one of
  `webdav_base_url` / `storage_path` (both or neither fails startup with a
  message naming the keys).
- **Uploads and scanning** — `upload_prefix` (default `immich/library`),
  `encoded_video_prefix`, `scan_workers` (1..32, default 8),
  `scan_interval_min` (0 disables), `thumb_cache_max_gb`, `trash_days`,
  `sidecar_write_back`.
- **Backup** — `backup_nas_path`, the WebDAV path `stainich backup` uses when
  `--out` is not given.
- **Libraries** — `libraries:` entries with `name`, `prefix`, `is_external`,
  `read_only`. Prefixes must be unique and must not overlap; the most specific
  one wins, and `read_only: true` refuses every write below that prefix with a
  `403`.
- **Immich import** — `path_prefixes` maps Immich's external library roots onto
  your prefixes; the built-in layout is mapped automatically.
- **Signed URL redirects (optional)** — `stream_base_url`, `lan_stream_base_url`,
  `stream_secret_file`, `stream_sign_path`, `stream_ttl_seconds`,
  `default_stream_mode`. See [Deployment](DEPLOYMENT.md#signed-redirects) and
  [`docs/signed-urls.md`](signed-urls.md).

## Observability endpoints

**`GET /health` and `GET /healthz`.** Unauthenticated probes that answer `200`
with `{"status":"ok","db":"ok","version":"..."}` while the database responds,
and `503` with `"degraded"` the moment it does not. They stay reachable during
maintenance mode — that is exactly when a probe matters — so a load balancer or
tunnel stops routing to a half-dead process.

**`GET /metrics`.** A zero-dependency Prometheus scrape in the text exposition
format (stdlib only; `go.mod` never grows). Access is safe by default: an
authenticated **admin** always passes; anyone else needs both
`metrics_enabled: true` (or `STAINICH_METRICS_ENABLED=true`) **and** a direct
loopback scrape with no forwarding headers — which is what keeps a public
tunnel out, since cloudflared and every reverse proxy set `X-Forwarded-For` or
`CF-Connecting-IP`. Everything else gets the same `404` an unknown path gets.
The scrape exports `stainich_up`, `stainich_info`, `stainich_users_total`,
`stainich_assets_total`, `stainich_db_size_bytes`, `stainich_jobs`,
`stainich_http_requests_*`, and the Go runtime's `go_goroutines` and
`go_memstats_*`.
