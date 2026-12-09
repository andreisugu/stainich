# Migration: neutral default paths

PicLite's defaults no longer name the machine the project was first deployed
on. Nothing changed for a config that sets these keys explicitly: only the
values used when a key is absent are different.

| Key | Before | After |
| --- | --- | --- |
| `upload_prefix` | `MediaServerData/Immich/library` | `immich/library` |
| `encoded_video_prefix` | `DutchFrankie/Immich/encoded-video` | `immich/encoded-video` |
| `backup_nas_path` | `MediaServerData/Backups/piclite.db.gz` | `backups/piclite.db.gz` |

To keep the previous behaviour, set them explicitly in `config.yml`:

```yaml
upload_prefix: "MediaServerData/Immich/library"
encoded_video_prefix: "DutchFrankie/Immich/encoded-video"
backup_nas_path: "MediaServerData/Backups/piclite.db.gz"
```

## Importer mapping

`import-immich` now derives its library mapping from `upload_prefix` and
`encoded_video_prefix` instead of carrying a fixed map of one deployment's
mounts. The longest entry in `path_prefixes` wins, then the built-in map runs.

Before, the built-in map was:

- `/usr/src/app/library` -> `MediaServerData/Gallery`
- `/data/library`, `upload/library` -> `MediaServerData/Immich/library`
- `/data/encoded-video`, `upload/encoded-video` -> `DutchFrankie/Immich/encoded-video`
- `/mnt/MediaServerData` -> `MediaServerData`
- `/mnt/DutchFrankie` -> `DutchFrankie`
- `/usr/src/app/external`, any path with a `Gallery/` segment -> `MediaServerData/Gallery`

After:

- `/data/library`, `upload/library` and `/usr/src/app/library` -> `upload_prefix`
- `/data/encoded-video`, `upload/encoded-video` -> `encoded_video_prefix`
- `/usr/src/app/external`, any path with a `Gallery/` segment -> `external/`
- everything else is left unchanged

Note the first line: `/usr/src/app/library` is Immich's managed library inside
its Docker image, so it now follows `upload_prefix` rather than being treated
as an external gallery. That is a correction, not a rename.

Re-add mount aliases with `path_prefixes`:

```yaml
path_prefixes:
  "/mnt/MediaServerData": "MediaServerData"
  "/mnt/DutchFrankie": "DutchFrankie"
  "/srv/photos": "MediaServerData"
```

The third entry keeps paths such as `/srv/photos/Gallery/trip/x.jpg` at
`MediaServerData/Gallery/trip/x.jpg`, which the old `Gallery/` heuristic
produced.

## Wording

User-visible strings, comments and docs now say "WebDAV host" instead of the
device name. No API route, response shape or config key changed.
