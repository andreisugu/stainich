# Release TODO

Deferred work that must be settled before PicLite is published. Nothing here
blocks development; each item is a decision already made, with the mechanical
steps left to run.

## 1. Module path: keep `chaonius/piclite` for now

The rename to `github.com/andreisugu/piclite` is postponed. Until it happens,
the module path stays `chaonius/piclite` and `README.md` deliberately does not
name it, so the README does not need editing when the rename lands.

Run the rename as its own commit, with no behaviour changes mixed in:

1. Change the module directive:

   ```sh
   go mod edit -module github.com/andreisugu/piclite
   ```

2. Rewrite the imports in every Go file:

   ```sh
   grep -rl 'chaonius/piclite' --include='*.go' . \
     | xargs sed -i 's|chaonius/piclite|github.com/andreisugu/piclite|g'
   ```

   Only Go files and `go.mod` carry the path today; this note mentions it too
   and will keep doing so. After the rewrite,
   `grep -rn 'chaonius/piclite' --include='*.go' .` must print nothing, and the
   module line in `go.mod` must be the new path.

3. Re-run the gate on the renamed tree:

   ```sh
   go mod tidy
   gofmt -s -l cmd internal
   CGO_ENABLED=0 go vet ./...
   CGO_ENABLED=0 go test ./...
   CGO_ENABLED=0 go build -trimpath ./cmd/piclite
   ```

4. Confirm the release guard still passes. It scans file contents, not import
   paths, so a clean rename changes nothing:

   ```sh
   go test ./internal/releasecheck -run TestNoDeploymentIdentifiers -v
   ```

5. CI needs no edit: every workflow path is relative (`./cmd/piclite`, `./...`).

6. Commit as `refactor: move module path to github.com/andreisugu/piclite` and
   mention in the body that no import behaviour changed.

Do not rename on a branch that also carries features or fixes; the diff is
mechanical and should read that way.

## 2. Decisions recorded

**Licence: AGPL-3.0.** `LICENSE` is the unmodified GNU Affero General Public
License version 3 text as published by the Free Software Foundation:

- source: `https://www.gnu.org/licenses/agpl-3.0.txt`, fetched once on
  2026-12-09;
- 34,523 bytes, 661 lines;
- SHA-256 `0d96a4ff68ad6d4b6f1f30f713b18d5184912ba8dd389f86aa7710db079abcb0`;
- title and version verified before commit: "GNU AFFERO GENERAL PUBLIC LICENSE",
  "Version 3, 19 November 2007".

Do not edit the file. If it is ever re-fetched, compare the hash above and
replace this note only if the upstream text genuinely changed.

## 3. Before the first public tag

- Pick the hosting location and add the remote, then push `main`.
- Tag the release and state the supported Immich app version in the notes. The
  API target is 3.4.2; the conformance test is the evidence.
- Build and publish `linux/amd64` and `linux/arm64` binaries with checksums, or
  say explicitly that only source is published.
- Re-read `README.md` for claims that have aged: sizes, the pre-release banner,
  the supported app version.
- Enable private vulnerability reporting on the repository, as `SECURITY.md`
  assumes it.
