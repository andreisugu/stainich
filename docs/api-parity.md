# Immich API parity

## Immich v4.0.1 (Wave 7.1)

The compatibility target is now Immich **v4.0.1**, with `/api/server/version`
reporting `4.0.1` and `featureLevel: 4` (`ServerFeatureLevelAlbumPinning`).
The mux registers **300 non-root route patterns: 299 `/api` routes plus the
`/.well-known/immich` discovery route**. This is 15 patterns more than the
historical 285-pattern measurement below.

The v4.0.1 diff against v4.0.0 is additive only: one new route,
`GET /api/albums/{id}/contributions` (`operationId: getAlbumContributions`,
permission `album.read`), returning `[]AlbumContributionResponseDto` — each
item `{"userId": "<uuid>", "assetCount": <int>}`, ordered by count descending
then owner id ascending, excluding locked and trashed assets. It is covered by
`TestV401AlbumContributions`.

The v4.0.0 layer (Waves 5.1 and 5.2B) added the eight PATCH twins beside their
existing PUT routes, album pinning and `AlbumV3`/`PendingResetV1` sync events,
bulk tag untag and tag-search operations, timeline `hasCoordinates`, the
phone-browser PKCE code exchange, and the required v4 preference/config fields.
These are covered by `TestV4*` tests; the older operation ledger has not been
presented as a fresh v4 OpenAPI diff, so it does not claim that every v4
operation is implemented.

## Historical v3.4.2 measurement

What the Immich mobile app can and cannot do against Stainich, measured against
the API surface Stainich claims to implement. Every statement here comes from a
diff or a live request, not from reading feature lists.

Measured on 2026-12-10 against the v3.4.2 OpenAPI document. The version reported
by `/api/server/version` has since moved to v4.0.1 as described above.

**Historical state: 285 routes registered, covering 262 of the 287 operations in
the spec; 25 are missing.** The 42 this line used to report was wrong: three
operations in the appendix are served by one route with a suffix switch
(`GET /assets/{id}/original`, `/thumbnail` and `/video/playback`), and a
pattern-level diff cannot see inside a switch. All three answer 302/200/302 on
the running server, so the appendix was corrected on 2026-12-11 rather than the
implementation. The eight `passkeys` operations closed on 2026-12-13, which moved
the remainder from 39 to 31; the six named `admin` operations closed on
2026-12-13 as well, which moved it to 25. That last number is the ledger's own
arithmetic, not a fresh spec diff: the vendored reference holds no admin
controller, so the seventh operation that row carried was never named and cannot
be re-derived. The `POST /admin/integrity/report` trigger added beside those six
is served too, so the remainder may be 24 — read it as "25, one unverified".
When this document was first written the numbers were 126 and 186. Every
operation closed since then is listed under "Closed since the first measurement";
the per-area remainder is the appendix below.

Parity says an operation answers; it does not say it answers quickly. The
latency of the endpoints the app polls is measured and recorded separately in
[performance.md](performance.md).

## How this was measured

1. Stainich's routes, straight from the mux: 285 patterns. Four metadata
   operations are served through two dispatcher patterns, so the pattern count
   is two lower than the operation count.
2. Baseline: 287 operations in the v3.4.2 spec (`open-api/immich-openapi-specs.json`
   at tag `v3.4.2` of the upstream repo; the vendored DTOs live in
   [`immich-v3.4.2-ref/`](immich-v3.4.2-ref/)).
3. Method-and-path diff with path parameters collapsed to `:p`, so
   `/assets/{id}/thumbnail` and `/assets/abc/thumbnail` compare equal.
4. Every significant gap was then probed against a running server, because a
   route can exist and still be useless: `200` with a real body, `200` with a
   hardcoded `[]`, or `404`.

To refresh the numbers:

```sh
grep -oE 'mux\.HandleFunc\("[A-Z]+ [^"]+"' internal/api/handler.go \
  | sed 's/mux\.HandleFunc("//; s/"$//' | sort > /tmp/stainich-routes.txt

curl -s -o /tmp/spec.json \
  https://raw.githubusercontent.com/immich-app/immich/v3.4.2/open-api/immich-openapi-specs.json
```

then diff `/tmp/spec.json` paths against `/tmp/stainich-routes.txt` as described
above.

### Two traps in that diff, both of which bit this document

1. **Wildcard routes.** Asset subresources are served by one pattern,
   `GET /api/assets/{id}/{action...}`, dispatched in `handleAssetSubresource`.
   A path-by-path diff cannot see inside it, so `thumbnail`, `original` and
   `video/playback` were reported missing even though they work (probed: `200`,
   `302`, `302`). Everything else under that prefix reaches the dispatcher's
   `default` branch and returns `404`, so those entries are real.
2. **Verb drift between versions.** v3.4.2 uses `PUT` where 4.x moved to `PATCH`
   (`/users/me`, `/users/me/preferences`, `/people/{id}`). Diffing against 4.0-rc
   made those look missing. They are implemented and return `200`; an earlier
   revision of this document wrongly listed settings as broken because of it.
   The reverse drift was real and is now closed on 2026-12-16: v3.4.2 registers
   `PATCH` *beside* `PUT` for five edits (`/assets`, `/assets/{id}`,
   `/users/me`, `/users/me/preferences`, `/people/{id}` — see the `@Patch`
   decorators in `immich-v3.4.2-ref/`), and only the `PUT` spelling was routed,
   so a client that sent `PATCH` got `405`. All five are registered now; the
   operation ledger below is unchanged because a pattern-level diff collapsed
   each pair onto its `PUT`, which is also why the appendix never listed them.

## Closed since the first measurement

Each item was implemented, tested and then probed live against a scratch library:

| Area | Operations | Notes |
|---|---|---|
| Tags | 9 | Real table plus a link table; `value` (lowercased name) is unique per owner. |
| Stacks | 7 | Membership already lived in `assets.stack_id`, so 3 imported stacks became visible immediately; only the primary choice needed a table. |
| Partners | 5 | One row per (owner, partner) with an `inTimeline` flag; self-share and unknown users are refused. |
| Notifications | 6 | Server-generated rows; the app lists, marks read and dismisses. |
| People | 4 | Merge (one transaction, ownership-checked), delete (faces kept with a null person) and create (all fields optional, future birth dates refused). |
| Search | 2 | `GET /search/person` and `POST /search/random`. |
| Duplicates | 4 | List, resolve, delete-group and dismiss. Checksum duplicates are structurally impossible (one live asset per owner+checksum), so the groups shown are perceptual: `asset_hashes` holds a 64-bit dHash per image, `stainich find-duplicates` fills it from cached thumbnails and runs the dHash + bucket-local CLIP screens, and `asset_duplicates` stores the result. `suggestedKeepAssetIds` is the highest-resolution copy, and a resolved or kept group stays dismissed. |
| Folder view | 2 | Lists files directly inside a folder, capped by `?size`, and answers the sidebar's `/view/folder/unique-paths` from the `asset_folder_counts` summary instead of an empty list. |
| Activities | 4 | Album comments and likes; a repeated like is idempotent. |
| API keys | 4 | Detail, rename, rotation (old secret stops working) and `/me`. |
| Sessions | 3 | Child session for casting (returns a working token), the pending-sync flag stored as sent, and locking a session by id. |
| Asset metadata | 6 | Key-value pairs per asset: upsert one or many, read one or all, delete by key, bulk delete. Values are JSON objects, stored and returned as such. |
| Shared links (edits) | 4 | Edit a link, add and remove its assets, and the password exchange (`POST /shared-links/login`), which is reachable with the key alone because the password is what is being checked. |
| Memories | 7 | Create, read, edit and delete, a total count, and asset membership. Stored memories are appended to the list beside the synthesised on-this-day groups, so a created memory appears where it was created from. |
| Asset extras | 2 | OCR text read (one entry per detected line) and the manual job enqueue, which accepts `refresh-faces` and refuses names this queue cannot run. |
| People curation | 5 | Reassign faces to another person, bulk delete, and the sharing rows behind `/people/users` (stored, not enforced; this is a one-user box). |
| Large-file search | 1 | `POST /search/large-assets` returns the owner's assets over 100 MiB, largest first, from the size column the usage index already covers. |
| Map, downloads, heatmap | 3 | Album map markers (from stored coordinates), the download size estimate, and a year of per-day counts. |
| Reverse geocoding | 2 | `GET /map/reverse-geocode` answers from an offline SQLite gazetteer built by `stainich geodata-update`, and `/system-metadata/reverse-geocoding-state` reports the file and its build time. One entry for a hit, `[]` over open water, `400` for a coordinate that is not one; with no dataset loaded the route keeps its old not-configured refusal and `/server/features` reports the flag false. |
| Queues | 5 | List, inspect, pause, empty and list jobs per queue. Pausing is enforced in the claim path, not just reported. |
| Faces and edits | 7 | Face list/create/reassign/delete over the existing face table, and a per-asset edit list kept as parameters rather than re-encoded pixels. |
| Jobs, licences, onboarding | 9 | The legacy job shapes over the existing queue, bounded cleanup jobs, licence keys stored and echoed without validation, and the onboarding dismissal the existing GET already read. |
| OAuth and album roles | 6 | Optional OpenID Connect: `authorize` starts an authorization-code flow with PKCE against the provider in `oauth.issuer_url` and returns the URL, `callback` exchanges the code for a session, `link` binds the signed-in account to the provider's `sub`, `unlink` removes it, and back-channel logout answers 204. With no provider configured every flow route answers `400 OAuth is not enabled` and unlink stays a 204 no-op. A caller-supplied `redirectUri` is accepted only for the `app.immich:///oauth-callback` deep link and this server's own `/login` or `/api/oauth/mobile-redirect`; the mobile redirect keeps the query so the app receives `code` and `state`. A collaborator role can be changed. |
| Admin reads | 12 | Per-user detail, heatmap, sessions, statistics and preferences; the config this server runs with; maintenance status and toggle; one notification insert; and the unlink-all no-op. |
| Asset copy | 1 | Copies EXIF, metadata pairs and edits between two assets with inserts only. |
| Config surface | 7 | `/config`, `/config/defaults`, `/public/config`, `/system-config`, its defaults, the storage-template options, and a `PUT` that refuses writes. The shape is generated from the spec so every section the app deserialises is present. |
| Libraries | 7 | Library records over a new table, with statistics counted from `assets.library_id`. The scan endpoint records that a scan was asked for rather than walking storage: importing belongs to the periodic scanner. |
| Backups and asset files | 8 | Lists, deletes and downloads the nightly `.sql.gz` backups from the directory the timer already writes, and exposes an asset's files on storage through the same streaming helper the original route uses. Backup names are validated against traversal before any filesystem call; restore, upload and file delete stay unbuilt. File delete is trash-only: a live asset answers 409 and keeps its bytes. Restore stages a validated copy and hands the swap to an ExecStartPre hook, since SQLite cannot replace its own file. |
| State and refusals | 8 | The two `/system-metadata` state answers, admin user restore, install detection, and three admin writes that refuse instead of accepting what they would drop. The reverse geocode route lives in the row above: it refuses only when no geodata file is loaded. |
| Download archive | 1 | `POST /download/archive` streams the originals as a store-only zip, one entry per asset named after `originalFileName` and disambiguated rather than overwritten. Ids are filtered exactly as `/download/info` filters them (unknown, foreign and trashed dropped), and more than 1000 in one request is refused before the first storage read. |
| Passkeys | 8 | WebAuthn Level 2 with no dependency: a bomb-safe CBOR decoder, COSE key parsing, ES256/RS256/EdDSA verification and a bounded in-memory challenge store (256 entries, two minutes, single use). Credentials live in `user_passkeys` with the COSE key stored verbatim; the relying party is the host name the server is served on, and the allowed origins are this request's own origin, `public_url` and `allowed_origins` — never a wildcard. The two unauthenticated ceremony routes share the `/auth/login` per-IP limiter, an unknown email answers the same empty `allowCredentials` a passkey-less account does, and a cross-user read, rename or delete answers 404 rather than 403. `featureLevel` is now `ServerFeatureLevel.Passkeys` (2), which the capability guard holds to the registered routes. |
| Live events | 2 | `GET`/`POST /socket.io/` speak Engine.IO v4 over long-polling for real: the handshake opens a session in a bounded hub (64 sessions, 16 queued events per session with drop-oldest, a 60 s reap), the poll blocks up to 20 s and returns the moment an event lands, and `POST 40` answers the Socket.IO namespace connect ack a client waits for before subscribing. Upload, trash, restore, metadata update and permanent delete each publish one `42["on_…",payload]` packet to that owner's sessions after the database write succeeds; with nobody polling, `Publish` returns after one mutex acquire and encodes nothing. No websocket upgrade is offered (`upgrades: []`), so the route is never gzip-buffered either. The hub is closed before `Shutdown`, which is what keeps a SIGTERM from waiting out an open poll. |
| SMTP mail | 1 | `POST /admin/notifications/test-email` sends through `internal/mailer`: net/smtp with STARTTLS, implicit TLS on 465, plain relay, AUTH PLAIN, a 10 s dial timeout and a ctx-bounded conversation, and any recipient, sender or subject carrying a CR or LF is refused rather than escaped. With no `smtp` block the route answers 400 and `/server/features` reports `email: false`; `notifications.smtp` in `/system-config` reports host, port, sender, username, `ignoreCert` and `secure` (port 465) and never the password. |
| Runtime settings | 2 | `PUT /system-config` and `PUT /admin/config` now persist a strict six-key allowlist — `server.loginPageMessage` (≤1000 B), `server.publicUsers`, `theme.customCss` (≤32 KiB), `trash.days` (0..3650), `trash.enabled`, `machineLearning.facialRecognition.minFaces` (1..100) — in the `meta` row `runtime_config_overrides_v1`. Everything else is still the config file: a leaf outside the allowlist that differs from what the client just read is refused with 400 naming it, while a full echoed `SystemConfigDto` whose only change is an allowlisted key is accepted, which is what the admin UI submits. The overrides are cached on the handler (loaded once, refreshed on write) and overlaid on `/system-config`, `/config`, `/public/config`, `/server/config` and `/server/theme`, so a read costs no query. |
| Integrity reports | 6 | `GET /admin/integrity/summary`, `GET`/`POST /admin/integrity/report`, `GET /admin/integrity/report/{id}/file`, `GET /admin/integrity/report/{type}/csv` and `DELETE /admin/integrity/report/{id}`. The check walks the configured library prefixes breadth-first (max depth 32, one directory at a time), comparing each storage listing against `PathSizesInDir` — one `idx_assets_path_size` range per directory — then streams every asset path once to catch a row whose folder the walk never reached. Findings are `missing_file` and `untracked_file`; counts stay exact while stored items stop at 50,000, so a mount that did not come up cannot fill the disk with the news. Reports are written atomically to `<data_dir>/integrity/<id>.json` with a small `.meta.json` beside them (the list and summary read that, never the findings), the newest five are kept, ids are matched against `^[a-zA-Z0-9_-]{1,64}$`, and one check runs at a time — a concurrent trigger answers 409. `checksum_mismatch` is a valid `{type}` export and answers a header, because nothing computes checksums yet. |

Asset metadata and memories now stream: `AssetMetadataV1`, `MemoriesV1`/`V2`
and `MemoryToAssetsV1` are emitted in checkpoint order, and removals leave
tombstones in `sync_deletes` (`AssetMetadataDeleteV1` carrying the key in
`parent_id`, `MemoryDeleteV1`). Memories gained the `update_id` column that made
that possible, and `asset_metadata` the index the first version went without.

The last of Immich v3.4.2's sync types followed, which closes the stream: every
request type in `SyncRequestType` is now answered with its own rows instead of an
empty list.

| Type | Where the cursor comes from | Tombstones |
|---|---|---|
| `PartnersV1` | `partners.update_id`, bumped on share and on an `inTimeline` change | `PartnerDeleteV1` holds the pair (`parent_id` shared by, `entity_id` shared with), so both sides of the share receive it |
| `PartnerAssetsV2` | `assets.update_id` of the partners who shared with the caller | `PartnerAssetDeleteV1` from the partner's own `AssetDeleteV1` rows |
| `PartnerAssetExifsV1` | `asset_exif.update_id` of those assets | none; an EXIF row goes with its asset |
| `StacksV1`, `PartnerStacksV1` | `MAX(assets.update_id)` over the members, bumped by create, primary change, member removal and dissolve | `StackDeleteV1` on dissolve and on "delete all stacks" |
| `AssetOcrV1` | `asset_ocr.update_id` | `AssetOcrDeleteV1` when a re-OCR keeps fewer lines |
| `AssetEditsV1` | `asset_edits.update_id` | `AssetEditDeleteV1` when an action leaves the list or the list is cleared |

Two shapes are worth stating because they are not rows: a stack is
`assets.stack_id`, so it has no table of its own and its cursor is the newest
member; and an OCR entry or an edit is one element of a JSON list, so each gets a
deterministic id from its parent and its position (`entityIndexID`), which is
what lets a later pass leave a tombstone for exactly the elements it dropped.
`partner_id = caller` never sees a `visibility = 'locked'` asset: the filter is in
the store query, not applied afterwards, and a test asserts a locked partner asset
and its EXIF stay out of both streams.

`GET /view/folder/unique-paths` is no longer a placeholder either. `assets` gained
a `folder_path` column, derived on every write (`assetFolderPath`: separators
trimmed, `""` for a file at the root) and indexed as
`idx_assets_owner_folder(owner_id, folder_path, deleted_at, visibility,
original_file_name, id)`; `asset_folder_counts` is a `WITHOUT ROWID` summary kept
exact by `AFTER INSERT/DELETE/UPDATE` triggers, the same pattern as
`asset_month_counts`. The sidebar is a primary-key range over that summary and the
folder page is one equality, both pinned by an `EXPLAIN QUERY PLAN` test, where
the old page was a `LIKE` plus `instr()` that decoded every path of the owner's
library for one folder. Both are backfilled once behind the `asset_folder_counts_v1`
marker and refreshed in `FinalizeImport`.

The archive streams for the same reason and at the same cost: a selection holds
one 64 KiB buffer and one storage read at a time, and nothing is re-encoded.
Measured live on 2026-12-11: twelve originals totalling 73,275,823 bytes became a
73,277,711-byte zip in 28.2 s behind a 0.24 s first byte (2.6 MB/s off the WebDAV
mount), with the process at 65 MB live and a 132.7 MB peak for the transfer; the
264 MB it sat at a minute later is the background thumbnail scanner, which was
decoding frames throughout. Two originals of 327,412 bytes took 0.83 s behind a
0.29 s first byte, and the archive's entry sizes summed to exactly the `totalSize`
`/download/info` had just quoted. The 1001-id refusal answered in 0.39 s, before
touching storage. `archive/zip` costs 53,248 bytes of binary (14,303,416 ->
14,356,664) and no dependency.

Who this is for: the browser, not the phone. The v3.4.2 Flutter app's
`download.service.dart` is 181 lines of per-asset `getAssetMedia` and never calls
`/download/archive`, so what closed here is the web client's selection download,
which asks `/download/info` for the size and then for the zip. Both routes take a
shared link as well as an account: `?key=` or `x-immich-share-key` authenticates
the link, and `allowDownload`, the expiry and the link password are enforced
exactly as `/assets/{id}/original` enforces them, so a link with downloads
switched off answers 403 and one that has expired or is missing its password
answers 401. The answer is then scoped to the link rather than to the account:
an `INDIVIDUAL` link is limited to its own asset ids, an `ALBUM` link to one
album read, and locked-folder and trashed assets are dropped in both cases. An
`albumId` the link does not carry is refused with 403 instead of being sized, and
an id the link never named is left out of the estimate and out of the zip. That
scope is resolved once per request, so a 500-id archive costs one album read
rather than one per id — the guard test counts the `album_assets` statements.
`slug` is still not a credential: slugs are stored and edited but never resolved
back to a link, so `?slug=` authenticates nothing. `edited` is accepted and
answered with the original, which is what Immich returns for an asset that has no
edited version; this server keeps edits as parameters and re-encodes nothing.

## Still missing, in the order I would take them

Nothing. Every operation still absent is named in the block below and was
declined there; the appendix is a ledger, not a queue.

## Deliberately not doing

- **Transcoding and HLS** (`/assets/{id}/video/stream/*`, 4 operations plus a
  worker). This is the only remaining item that needs a new pipeline, an
  encoded-video store and CPU time per video. It is the opposite of frugal for a
  single-user server that plays what the client can already decode.
- **The rest of the admin surface**: maintenance mode, notification templates,
  external libraries, plugins, workflows, cluster groups. Database backups,
  integrity reports, the SMTP test message and the allowlisted runtime settings
  are implemented now, so what is left of that block is what no phone session can
  reach and this deployment does not run.
- ~~**The `PATCH` spellings**~~: closed on 2026-12-16. v3.4.2 publishes them
  beside the `PUT` routes, so they were a real gap and not a 4.x preview.

## Appendix: every missing operation by area

| Area | Missing operations | Endpoints |
|---|---|---|
| `assets` | 4 | `GET /assets/{id}/video/stream/main.m3u8`<br>`DELETE /assets/{id}/video/stream/{sessionId}`<br>`GET /assets/{id}/video/stream/{sessionId}/{variantIndex}/playlist.m3u8`<br>`GET /assets/{id}/video/stream/{sessionId}/{variantIndex}/{filename}` |
| `cluster-groups` | 8 | `GET /cluster-groups/requests`<br>`DELETE /cluster-groups/requests/{id}`<br>`POST /cluster-groups/requests/{id}/accept`<br>`POST /cluster-groups/{id}/leave`<br>`POST /cluster-groups/{id}/regenerate-people`<br>`GET /cluster-groups/{id}/requests`<br>`PUT /cluster-groups/{id}/requests`<br>`GET /cluster-groups/{id}/users` |
| `workflows` | 8 | `GET /workflows`<br>`POST /workflows`<br>`GET /workflows/triggers`<br>`DELETE /workflows/{id}`<br>`GET /workflows/{id}`<br>`PUT /workflows/{id}`<br>`GET /workflows/{id}/logs`<br>`GET /workflows/{id}/share` |
| `plugins` | 4 | `GET /plugins`<br>`GET /plugins/methods`<br>`GET /plugins/templates`<br>`GET /plugins/{id}` |

Counts are per operation, not per path. Read this with the two traps above in
mind. One more trap this table has already fallen into: a route that dispatches
on the tail of its path hides its operations from a pattern-level diff, which is
how the three media endpoints above were listed as missing while serving 200s.
Probe before you add a row.

The `admin` row that used to open this table is gone: all six operations it named
are served, and `POST /admin/integrity/report` beside them. The row reported a
seventh operation it never named, and the vendored reference has no admin
controller to recover the name from, so the remainder above is 25 by the ledger's
arithmetic and may be 24. Do not read it to four significant figures.

