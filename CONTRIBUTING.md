# Contributing to Stainich

Stainich is pre-release and small on purpose. Changes are welcome when they keep
it a single static binary with no sidecars: no Postgres, no Redis, no ML
service, no `ffmpeg` subprocess, no CGO.

By submitting a contribution you agree to license it under AGPL-3.0, the same
licence as the project. There is no CLA and no copyright assignment.

## Before you start

- Open an issue for anything larger than a bug fix or a doc correction. The
  project has strong opinions about what it refuses to depend on.
- Read `ARCHITECTURE.md`. The resource budgets there are requirements, not
  aspirations.
- Do not add a dependency that pulls in CGO or a background daemon. Check
  `go.mod` before and after.

## Build and test

Go 1.22.2 or newer is required; the module declares `go 1.22.2`.

```sh
make build      # CGO_ENABLED=0, -trimpath, stripped, version stamped
make test       # CGO_ENABLED=0 go test -v ./...
make vet        # CGO_ENABLED=0 go vet ./...
make fmt        # gofmt -s -w cmd internal
```

Tests are hermetic. They use `httptest`, a temporary SQLite file and an
in-memory WebDAV server; nothing reaches the network. Keep it that way: a test
that needs a real host belongs behind a skip, and there are none today.

The Immich contract lives in `internal/api/api_test.go`
(`TestImmichV342MobileConformance`). It drives the real HTTP stack, so routing,
auth, JSON shapes and streaming are covered together. When you add or change a
route, extend that test or add a focused one next to it.

## The gate

Run all of this before you commit; CI runs the same set.

```sh
gofmt -s -l cmd internal     # must print nothing
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go build -trimpath ./cmd/stainich
```

`gofmt -s -l` is the check; `gofmt -s -w` (or `make fmt`) rewrites. Never commit
code that fails the check.

## No fleet identifiers

`internal/releasecheck` is a test that scans every `.go`, `.md`, `.yml`, `.sh`,
`.lua`, `.conf`, `.js`, `.css`, `.html`, `.json` and `.txt` file, plus the
Makefile, for deployment-specific strings: machine names, personal account
names, overlay-network hostnames and private addresses other than the
RFC1918 documentation range.

`TestNoDeploymentIdentifiers` fails the build when one appears. Treat that as a
hard failure, not a lint warning:

- Do not add an exception to `skipPaths`. The only sanctioned channel for
  quoting legacy values is a `docs/migration-*` file, whose purpose is to let an
  operator restore old defaults.
- Do not name a real host, share, LAN address or account in code, examples,
  tests or docs. Use `example.com`, `127.0.0.1` and clearly fake names.
- Defaults must be neutral (`immich/library`, `immich/encoded-video`,
  `backups/stainich.db.gz`).

Run it alone with:

```sh
go test ./internal/releasecheck -run TestNoDeploymentIdentifiers -v
```

If it reports a finding, fix the text; do not weaken the guard.

## Commit style

Conventional Commits, one logical change per commit:

```
fix(api): keep video playback on the configured stream mode
feat(scanner): clamp scan workers to the measured knee
docs: describe the signed-URL verifier checklist
test(store): cover trashed assets in the timeline query
ci: cross-build linux/amd64 and linux/arm64
```

- `type(scope): summary` in the imperative mood, at most 72 characters.
- A body explains why, not what; the diff already says what.
- Do not hand-edit generated output. There is none today; if one is added,
  commit the generator and its output together and document how to regenerate
  in the same change.
- Never add author or licence headers to source files. The repository-level
  `LICENSE` covers the tree.

## Documentation expectations

A behaviour change updates the docs that describe it:

- New or changed config keys: `config.example.yml` and, if the design shifts,
  `ARCHITECTURE.md`.
- New or changed API behaviour: the conformance test and any affected note in
  `ARCHITECTURE.md`.
- Signed-URL changes: `docs/signed-urls.md`, including the worked example and
  its pinned test vector in `internal/storage/webdav_test.go`.
- Operational changes: `README.md` deployment notes.

## Pull requests

- CI must be green: gofmt, vet, test, static build, both cross-builds.
- Say which Immich app version and endpoint you exercised, if the change is
  API-visible.
- Call out anything you could not test in this environment; an honest gap is
  better than a silent assumption.
- Keep the diff focused. Drive-by reformatting makes review harder and will be
  asked to split.
