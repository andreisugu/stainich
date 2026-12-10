# Immich API parity

What the Immich mobile app can and cannot do against PicLite, measured against
the API surface PicLite claims to implement. Every statement here comes from a
diff or a live request, not from reading feature lists.

Measured on 2026-12-10 against the v3.4.2 OpenAPI document (the same version
`/api/server/version` reports).

**Current state: 263 routes registered, covering 244 of the 287 operations in
the spec; 43 are missing.**
When this document was first written the numbers were 126 and 186. Every
operation closed since then is listed under "Closed since the first measurement";
the per-area remainder is the appendix below.

## How this was measured

1. PicLite's routes, straight from the mux: 263 patterns. Four metadata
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
  | sed 's/mux\.HandleFunc("//; s/"$//' | sort > /tmp/piclite-routes.txt

curl -s -o /tmp/spec.json \
  https://raw.githubusercontent.com/immich-app/immich/v3.4.2/open-api/immich-openapi-specs.json
```

then diff `/tmp/spec.json` paths against `/tmp/piclite-routes.txt` as described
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
| Duplicates | 4 | Implemented, and honest: PicLite enforces one live asset per (owner, checksum), so the list is empty by design here. |
| Folder view | 1 | Lists files directly inside a folder, capped by `?size`. |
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
| Queues | 5 | List, inspect, pause, empty and list jobs per queue. Pausing is enforced in the claim path, not just reported. |
| Faces and edits | 7 | Face list/create/reassign/delete over the existing face table, and a per-asset edit list kept as parameters rather than re-encoded pixels. |
| Jobs, licences, onboarding | 9 | The legacy job shapes over the existing queue, bounded cleanup jobs, licence keys stored and echoed without validation, and the onboarding dismissal the existing GET already read. |
| OAuth and album roles | 6 | Callback/link/authorize state that OAuth is not enabled, unlink and logout succeed as no-ops, the mobile redirect hands back the deep link, and a collaborator role can be changed. |
| Admin reads | 12 | Per-user detail, heatmap, sessions, statistics and preferences; the config this server runs with; maintenance status and toggle; one notification insert; and the unlink-all no-op. |
| Asset copy | 1 | Copies EXIF, metadata pairs and edits between two assets with inserts only. |
| Config surface | 7 | `/config`, `/config/defaults`, `/public/config`, `/system-config`, its defaults, the storage-template options, and a `PUT` that refuses writes. The shape is generated from the spec so every section the app deserialises is present. |
| Libraries | 7 | Library records over a new table, with statistics counted from `assets.library_id`. The scan endpoint records that a scan was asked for rather than walking storage: importing belongs to the periodic scanner. |
| Backups and asset files | 8 | Lists, deletes and downloads the nightly `.sql.gz` backups from the directory the timer already writes, and exposes an asset's files on storage through the same streaming helper the original route uses. Backup names are validated against traversal before any filesystem call; restore, upload and file delete stay unbuilt. File delete is trash-only: a live asset answers 409 and keeps its bytes. Restore stages a validated copy and hands the swap to an ExecStartPre hook, since SQLite cannot replace its own file. |
| State and refusals | 8 | The two `/system-metadata` state answers, a reverse geocode that says it is not configured, admin user restore, install detection, and three admin writes that refuse instead of accepting what they would drop. |

Asset metadata and memories now stream: `AssetMetadataV1`, `MemoriesV1`/`V2`
and `MemoryToAssetsV1` are emitted in checkpoint order, and removals leave
tombstones in `sync_deletes` (`AssetMetadataDeleteV1` carrying the key in
`parent_id`, `MemoryDeleteV1`). Memories gained the `update_id` column that made
that possible, and `asset_metadata` the index the first version went without.

Still not streamed: partners, stacks, OCR and edits. Those tables have no
`update_id` of their own, so each needs a derived ordering before it can join the
stream; nothing there is more than a page of work once that exists.

## Still missing, in the order I would take them

Nothing left in this tier. What remains is the block below, deliberately skipped.

## Deliberately not doing

- **Transcoding and HLS** (`/assets/{id}/video/stream/*`, 4 operations plus a
  worker). This is the only remaining item that needs a new pipeline, an
  encoded-video store and CPU time per video. It is the opposite of frugal for a
  single-user server that plays what the client can already decode.
- **Passkeys** (8): WebAuthn needs a challenge store, credential storage and a
  second authentication path. The password flow works.
- **Admin surface** (28): database backups, integrity reports, maintenance mode,
  notification templates, external libraries, plugins, workflows, cluster groups.
  None of it is reachable from a phone session, and this deployment is one user.
- **The `PATCH` spellings**: only matter once the client moves to 4.x, where the
  login flow changes anyway (`POST /auth/code` + `/exchange`, also absent).

## Appendix: every missing operation by area

| Area | Missing operations | Endpoints |
|---|---|---|
| `admin` | 7 | `GET /admin/integrity/report`<br>`DELETE /admin/integrity/report/{id}`<br>`GET /admin/integrity/report/{id}/file`<br>`GET /admin/integrity/report/{type}/csv`<br>`GET /admin/integrity/summary`<br>`POST /admin/notifications/test-email` |
| `assets` | 7 | `GET /assets/{id}/original`<br>`GET /assets/{id}/thumbnail`<br>`GET /assets/{id}/video/playback`<br>`GET /assets/{id}/video/stream/main.m3u8`<br>`DELETE /assets/{id}/video/stream/{sessionId}`<br>`GET /assets/{id}/video/stream/{sessionId}/{variantIndex}/playlist.m3u8`<br>`GET /assets/{id}/video/stream/{sessionId}/{variantIndex}/{filename}` |
| `cluster-groups` | 8 | `GET /cluster-groups/requests`<br>`DELETE /cluster-groups/requests/{id}`<br>`POST /cluster-groups/requests/{id}/accept`<br>`POST /cluster-groups/{id}/leave`<br>`POST /cluster-groups/{id}/regenerate-people`<br>`GET /cluster-groups/{id}/requests`<br>`PUT /cluster-groups/{id}/requests`<br>`GET /cluster-groups/{id}/users` |
| `passkeys` | 8 | `GET /passkeys`<br>`POST /passkeys/authentication/finish`<br>`POST /passkeys/authentication/start`<br>`POST /passkeys/registration/finish`<br>`POST /passkeys/registration/start`<br>`DELETE /passkeys/{id}`<br>`GET /passkeys/{id}`<br>`PATCH /passkeys/{id}` |
| `workflows` | 8 | `GET /workflows`<br>`POST /workflows`<br>`GET /workflows/triggers`<br>`DELETE /workflows/{id}`<br>`GET /workflows/{id}`<br>`PUT /workflows/{id}`<br>`GET /workflows/{id}/logs`<br>`GET /workflows/{id}/share` |
| `plugins` | 4 | `GET /plugins`<br>`GET /plugins/methods`<br>`GET /plugins/templates`<br>`GET /plugins/{id}` |
| `download` | 1 | `POST /download/archive` |

Counts are per operation, not per path. Read this with the two traps above in
mind.
