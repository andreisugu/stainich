# Immich API parity

What the Immich mobile app can and cannot do against PicLite, measured against
the API surface PicLite claims to implement. Every statement below comes from a
diff or a live request, not from reading feature lists.

Measured on 2026-12-10 against the v3.4.2 OpenAPI document (the same version
`/api/server/version` reports).

## How this was measured

1. PicLite's routes, straight from the mux: 126 operations.
2. Baseline: 287 operations in the v3.4.2 spec (`open-api/immich-openapi-specs.json`
   at tag `v3.4.2` of the upstream repo; the vendored DTOs live in
   [`immich-v3.4.2-ref/`](immich-v3.4.2-ref/)).
3. Method-and-path diff with path parameters collapsed to `:p`, so
   `/assets/{id}/thumbnail` and `/assets/abc/thumbnail` compare equal.
4. Every significant gap was then probed against a running server, because a
   route can exist and still be useless: `200` with a real body, `200` with a
   hardcoded `[]`, or `404`. The probe results are quoted in the tables.

To refresh the numbers:

```sh
grep -oE 'mux\.HandleFunc\("[A-Z]+ [^"]+"' internal/api/handler.go \
  | sed 's/mux\.HandleFunc("//; s/"$//' | sort > /tmp/piclite-routes.txt

curl -s -o /tmp/spec.json \
  https://raw.githubusercontent.com/immich-app/immich/v3.4.2/open-api/immich-openapi-specs.json
```

then diff `/tmp/spec.json` paths against `/tmp/piclite-routes.txt` as described
above. 186 operations are missing today.

### Two traps in that diff, both of which bit this document

Read the appendix with these in mind; it is a raw mechanical diff.

1. **Wildcard routes.** Asset subresources are served by one pattern,
   `GET /api/assets/{id}/{action...}`, dispatched in `handleAssetSubresource`.
   A path-by-path diff cannot see inside it, so `thumbnail`, `original` and
   `video/playback` were reported missing even though they work (probed: `200`,
   `302`, `302`). Everything else under that prefix reaches the dispatcher's
   `default` branch and returns `404`, so those entries are real.
2. **Verb drift between versions.** v3.4.2 uses `PUT` where 4.x moved to `PATCH`
   (`/users/me`, `/users/me/preferences`, `/people/{id}`). Diffing against 4.0-rc
   made those look missing. They are implemented and return `200`; the earlier
   revision of this document wrongly listed settings as broken because of it.

## Tier 1: visible in the app

Ordered by how often a normal session hits it. Every row was reproduced against a
running server; the ones that turned out to work are in "Looks missing but is not".

| # | Feature | What the user sees | Missing endpoints |
|---|---|---|---|
| 1 | Person search | Typing a person's name returns nothing. | `GET /search/person` |
| 2 | People management | Can rename (that works), but cannot merge two people, delete one, or create one by hand. Duplicate people accumulate with no fix. | `POST /people/merge`, `POST /people/{id}/merge`, `DELETE /people/{id}`, `DELETE /people`, `POST /people`, `PUT /people/{id}/reassign`, `GET/DELETE/PUT /people/users` |
| 3 | Duplicates | Dedupe screen fails to load. | `GET /duplicates`, `POST /duplicates/resolve`, `DELETE /duplicates[/{id}]` |
| 4 | Album activity | Comments and likes are unavailable. | `GET/POST /activities`, `/activities/statistics`, `DELETE /activities/{id}` |
| 5 | Bulk download | Downloading a selection or an album fails. | `POST /download/info`, `POST /download/archive` |
| 6 | Folder view | Folder browsing is unavailable. | `GET /view/folder` |
| 7 | Asset metadata | Date, description and location cannot be edited. | `PUT /assets/{id}/metadata`, `PUT/DELETE /assets/metadata`, `/assets/{id}/metadata/{key}` |
| 8 | Image edits | Rotate/crop does not save. | `GET/PUT/DELETE /assets/{id}/edits` |
| 9 | Random search | The shuffle/"random" action fails. | `POST /search/random`, `POST /search/large-assets` |
| 10 | Memories writes | Memories that exist render, but cannot be created or deleted. | `POST /memories`, `PUT/DELETE /memories/{id}`, `PUT/DELETE /memories/{id}/assets` |
| 11 | Shared links | A link cannot be renamed, and assets cannot be added or removed after creation. | `PATCH /shared-links/{id}`, `PUT/DELETE /shared-links/{id}/assets`, `POST /shared-links/login` |
| 12 | Partner sharing | Cannot invite or remove a partner. | `POST /partners`, `PUT/DELETE /partners/{id}`, `POST /partners/{id}` |
| 13 | Passkeys | Passkey login unavailable. | `/passkeys/*` (8 operations) |
| 14 | Sessions | Cannot revoke or lock another session from the app. | `POST /sessions`, `PUT /sessions/{id}`, `POST /sessions/{id}/lock` |
| 15 | API keys | The list works, but a key's detail, rename and rotation do not. | `GET/PUT /api-keys/{id}`, `POST /api-keys/{id}/rotate`, `GET /api-keys/me` |

## Tier 2: the route exists but is a hardcoded stub

These return `200` with `[]` and no store access, so the app renders an empty
screen rather than an error. That is worse than a 404: it looks like data loss.

| Endpoint | Implementation | Effect |
|---|---|---|
| `GET /tags` | `writeJSON(w, 200, []any{})` | Tags screen always empty; `POST /tags` is 404 |
| `GET /stacks` | `writeJSON(w, 200, []any{})` | Stacks never appear; `POST /stacks` is 404 |
| `GET /partners` | `writeJSON(w, 200, []any{})` | Partner list always empty |
| `GET /notifications` | `writeJSON(w, 200, []any{})` | Notifications always empty |

`GET /memories` is *not* a stub: it reads real assets through
`ListMemoriesOnThisDay`.

## Tier 3: admin and operations only

Not reachable from a normal mobile session, but they matter for running the
server from the app or for a second admin: `/admin/*` (28 operations, including
database backups, integrity reports, maintenance mode, notification templates),
`/jobs` and `/queues` (control the worker queues, trigger jobs by hand),
`PUT /system-config` (the app's server settings form), `/libraries/*` (external
library management), `/plugins`, `/workflows`, `/cluster-groups`.

## Looks missing but is not

Verified with live requests, so nobody re-implements them:

- `GET /assets/{id}/thumbnail` *(works via the wildcard dispatcher)* returns image bytes (`200`).
- `GET /assets/{id}/original` *(works via the wildcard dispatcher)* returns `302` to the signed stream URL, which is the
  contract the app expects.
- `GET /assets/{id}/video/playback` *(works via the wildcard dispatcher)* also returns `302`, so playback works for
  anything the client can decode natively.
- `PATCH /albums/{id}` exists (the probe's 404 was "album not found" for a fake id).
- `PUT /users/me`, `PUT /users/me/preferences` and `PUT /people/{id}` all return
  `200`: settings toggles persist, the profile name changes, and people can be
  renamed. The `PATCH` spellings in the 4.x spec are simply a different verb.
- `GET /users/me/preferences` exists and returns a populated object; only the
  write half is missing.
- `GET /people` is real (reads faces and persons), including `withHidden`.
- Trash (`POST /trash/restore`, `/trash/empty`) and archive are implemented.

## The structural gap: no transcode or HLS

`/assets/{id}/video/playback` redirects to the original bytes. Immich instead
offers a transcoding pipeline plus HLS (`/assets/{id}/video/stream/*.m3u8`,
`DELETE /assets/{id}/video/stream/{sessionId}`). Consequence: a clip the client
cannot decode (HEVC in some browsers, ProRes, odd containers) plays in Immich and
fails here. Fixing it properly means a transcode job, an encoded-video store and
an HLS session manager — the largest single item on this list.

## Forward-compatibility risk

`POST /auth/code` and `POST /auth/exchange` are absent. They carry the login flow
introduced in Immich 4.x. The v3.4.2 client logs in through the older flow, so
nothing breaks today; updating the app past 4.0 would lock out every client until
those two endpoints exist.

## Recommended order

Revised after probing, because the first two items of the previous revision were
already implemented under different verbs.

1. **Person search plus random search** (`GET /search/person`,
   `POST /search/random`). Purely additive: read people by name and shuffle a
   timeline page. Acceptance: typing a person's name returns their photos; the
   shuffle action returns a different page each call.
2. **People merge and delete** (`POST /people/merge`, `DELETE /people/{id}`,
   `DELETE /people`). The rename path already works, so this closes the one
   management gap that matters, and the embeddings behind it were only just
   fixed. Acceptance: merge two people and both face sets end up on one person;
   deleting a person removes its faces from the grid.
3. **Make the four stubs real**, tags first: simplest schema (`tag` +
   `tag_asset`) and it unblocks the tag screen end to end.

Deliberately deferred: transcode/HLS (large), admin surface (rarely needed from a
phone), `cluster-groups` and `workflows` (multi-user / automation features this
deployment does not use), and the `PATCH` spellings (only matter once the client
moves to 4.x, where the login flow changes anyway).

## Appendix: every missing operation by area

| Area | Missing operations | Endpoints |
|---|---|---|
| `admin` | 28 | `POST /admin/auth/unlink-all`<br>`GET /admin/config`<br>`PUT /admin/config`<br>`GET /admin/config/defaults`<br>`DELETE /admin/database-backups`<br>`GET /admin/database-backups`<br>`POST /admin/database-backups/start-restore`<br>`POST /admin/database-backups/upload`<br>`GET /admin/database-backups/{filename}`<br>`GET /admin/integrity/report`<br>`DELETE /admin/integrity/report/{id}`<br>`GET /admin/integrity/report/{id}/file`<br>`GET /admin/integrity/report/{type}/csv`<br>`GET /admin/integrity/summary`<br>`POST /admin/maintenance`<br>`GET /admin/maintenance/detect-install`<br>`POST /admin/maintenance/login`<br>`GET /admin/maintenance/status`<br>`POST /admin/notifications`<br>`POST /admin/notifications/templates/{name}`<br>`POST /admin/notifications/test-email`<br>`GET /admin/users/{id}`<br>`GET /admin/users/{id}/calendar-heatmap`<br>`GET /admin/users/{id}/preferences`<br>`PUT /admin/users/{id}/preferences`<br>`POST /admin/users/{id}/restore`<br>`GET /admin/users/{id}/sessions`<br>`GET /admin/users/{id}/statistics` |
| `assets` | 19 | `PUT /assets/copy`<br>`POST /assets/jobs`<br>`DELETE /assets/metadata`<br>`PUT /assets/metadata`<br>`DELETE /assets/{id}/edits`<br>`GET /assets/{id}/edits`<br>`PUT /assets/{id}/edits`<br>`GET /assets/{id}/metadata`<br>`PUT /assets/{id}/metadata`<br>`DELETE /assets/{id}/metadata/{key}`<br>`GET /assets/{id}/metadata/{key}`<br>`GET /assets/{id}/ocr`<br>`GET /assets/{id}/original` *(works via the wildcard dispatcher)*<br>`GET /assets/{id}/thumbnail` *(works via the wildcard dispatcher)*<br>`GET /assets/{id}/video/playback` *(works via the wildcard dispatcher)*<br>`GET /assets/{id}/video/stream/main.m3u8`<br>`DELETE /assets/{id}/video/stream/{sessionId}`<br>`GET /assets/{id}/video/stream/{sessionId}/{variantIndex}/playlist.m3u8`<br>`GET /assets/{id}/video/stream/{sessionId}/{variantIndex}/{filename}` |
| `people` | 9 | `DELETE /people`<br>`POST /people`<br>`POST /people/merge`<br>`DELETE /people/users`<br>`GET /people/users`<br>`PUT /people/users`<br>`DELETE /people/{id}`<br>`POST /people/{id}/merge`<br>`PUT /people/{id}/reassign` |
| `cluster-groups` | 8 | `GET /cluster-groups/requests`<br>`DELETE /cluster-groups/requests/{id}`<br>`POST /cluster-groups/requests/{id}/accept`<br>`POST /cluster-groups/{id}/leave`<br>`POST /cluster-groups/{id}/regenerate-people`<br>`GET /cluster-groups/{id}/requests`<br>`PUT /cluster-groups/{id}/requests`<br>`GET /cluster-groups/{id}/users` |
| `passkeys` | 8 | `GET /passkeys`<br>`POST /passkeys/authentication/finish`<br>`POST /passkeys/authentication/start`<br>`POST /passkeys/registration/finish`<br>`POST /passkeys/registration/start`<br>`DELETE /passkeys/{id}`<br>`GET /passkeys/{id}`<br>`PATCH /passkeys/{id}` |
| `tags` | 8 | `POST /tags`<br>`PUT /tags`<br>`PUT /tags/assets`<br>`DELETE /tags/{id}`<br>`GET /tags/{id}`<br>`PUT /tags/{id}`<br>`DELETE /tags/{id}/assets`<br>`PUT /tags/{id}/assets` |
| `workflows` | 8 | `GET /workflows`<br>`POST /workflows`<br>`GET /workflows/triggers`<br>`DELETE /workflows/{id}`<br>`GET /workflows/{id}`<br>`PUT /workflows/{id}`<br>`GET /workflows/{id}/logs`<br>`GET /workflows/{id}/share` |
| `libraries` | 7 | `POST /libraries`<br>`DELETE /libraries/{id}`<br>`GET /libraries/{id}`<br>`PUT /libraries/{id}`<br>`POST /libraries/{id}/scan`<br>`GET /libraries/{id}/statistics`<br>`POST /libraries/{id}/validate` |
| `memories` | 7 | `POST /memories`<br>`GET /memories/statistics`<br>`DELETE /memories/{id}`<br>`GET /memories/{id}`<br>`PUT /memories/{id}`<br>`DELETE /memories/{id}/assets`<br>`PUT /memories/{id}/assets` |
| `stacks` | 6 | `DELETE /stacks`<br>`POST /stacks`<br>`DELETE /stacks/{id}`<br>`GET /stacks/{id}`<br>`PUT /stacks/{id}`<br>`DELETE /stacks/{id}/assets/{assetId}` |
| `notifications` | 5 | `DELETE /notifications`<br>`PUT /notifications`<br>`DELETE /notifications/{id}`<br>`GET /notifications/{id}`<br>`PUT /notifications/{id}` |
| `oauth` | 5 | `POST /oauth/backchannel-logout`<br>`POST /oauth/callback`<br>`POST /oauth/link`<br>`GET /oauth/mobile-redirect`<br>`POST /oauth/unlink` |
| `queues` | 5 | `GET /queues`<br>`GET /queues/{name}`<br>`PUT /queues/{name}`<br>`DELETE /queues/{name}/jobs`<br>`GET /queues/{name}/jobs` |
| `activities` | 4 | `GET /activities`<br>`POST /activities`<br>`GET /activities/statistics`<br>`DELETE /activities/{id}` |
| `api-keys` | 4 | `GET /api-keys/me`<br>`GET /api-keys/{id}`<br>`PUT /api-keys/{id}`<br>`POST /api-keys/{id}/rotate` |
| `asset-files` | 4 | `GET /asset-files`<br>`DELETE /asset-files/{id}`<br>`GET /asset-files/{id}`<br>`GET /asset-files/{id}/download` |
| `duplicates` | 4 | `DELETE /duplicates`<br>`GET /duplicates`<br>`POST /duplicates/resolve`<br>`DELETE /duplicates/{id}` |
| `faces` | 4 | `GET /faces`<br>`POST /faces`<br>`DELETE /faces/{id}`<br>`PUT /faces/{id}` |
| `partners` | 4 | `POST /partners`<br>`DELETE /partners/{id}`<br>`POST /partners/{id}`<br>`PUT /partners/{id}` |
| `plugins` | 4 | `GET /plugins`<br>`GET /plugins/methods`<br>`GET /plugins/templates`<br>`GET /plugins/{id}` |
| `shared-links` | 4 | `POST /shared-links/login`<br>`PATCH /shared-links/{id}`<br>`DELETE /shared-links/{id}/assets`<br>`PUT /shared-links/{id}/assets` |
| `users` | 4 | `GET /users/me/calendar-heatmap`<br>`DELETE /users/me/license`<br>`PUT /users/me/license`<br>`DELETE /users/me/onboarding` |
| `jobs` | 3 | `GET /jobs`<br>`POST /jobs`<br>`PUT /jobs/{name}` |
| `search` | 3 | `POST /search/large-assets`<br>`GET /search/person`<br>`POST /search/random` |
| `server` | 3 | `DELETE /server/license`<br>`GET /server/license`<br>`PUT /server/license` |
| `sessions` | 3 | `POST /sessions`<br>`PUT /sessions/{id}`<br>`POST /sessions/{id}/lock` |
| `system-config` | 3 | `PUT /system-config`<br>`GET /system-config/defaults`<br>`GET /system-config/storage-template-options` |
| `albums` | 2 | `GET /albums/{id}/map-markers`<br>`PUT /albums/{id}/user/{userId}` |
| `config` | 2 | `GET /config`<br>`GET /config/defaults` |
| `download` | 2 | `POST /download/archive`<br>`POST /download/info` |
| `public` | 2 | `GET /public/config`<br>`GET /public/config/defaults` |
| `system-metadata` | 2 | `GET /system-metadata/reverse-geocoding-state`<br>`GET /system-metadata/version-check-state` |
| `map` | 1 | `GET /map/reverse-geocode` |
| `view` | 1 | `GET /view/folder` |

Counts are per operation, not per path: a path with `GET` and `PATCH` where only
`GET` is implemented contributes one entry.
