---
type: Reference
title: "Release and stability contract"
description: "Pre-1.0 0.x release cadence, CI race and end-to-end gates, forward-only SQLite migrations, pinned schema_version: 1 wire envelope, and criteria before 1.0."
status: stable
tags: [operations, release, stability, versioning]
---

# Release and stability contract

Operational summary of [Decision 0022](../decisions/0022-pre-1.0-release-line.md) and the
compatibility and verification guarantees enforced across the `0.x` release line.

## Pre-1.0 `0.x` release cadence

- The release line starts at `v0.1.0` and advances through `0.x` releases managed by
  `release-please` (`release-please-config.json`, `bump-minor-pre-major: true`) from
  conventional commits on `main`.
- `CHANGELOG.md` and `docs/operations/CHANGELOG.md` are kept byte-identical by the release
  workflow.
- Each release builds and publishes the static `exocomp` binary, its `.sha256` checksum, and
  the resolved `MANIFEST.json` toolchain pin manifest.

## Verification gates

| Gate | Scope | Where it runs |
|---|---|---|
| `make check` | `gofmt`, `go vet`, `golangci-lint`, `go mod tidy -diff`, `go test -short ./...` | Pre-commit hook and PR fast lane |
| `make check-race` | `fmt-check`, `go vet`, `golangci-lint`, `go mod tidy -diff`, and `go test -race ./...` (sharded in CI with `tofu`, `restic`, `sops`, `age`, `ansible-core`) | CI (`ci.yml`) and worktree merges to `main` |
| `make image && make budgets` | Container image build, image size ceiling, idle RSS ceiling, dated BOM checks | CI on `packaging/**` changes and `main` |
| `okf validate docs && okf lint docs` | OKF v0.2 structure, frontmatter, and relative links (0 errors, 0 warnings) | CI on `docs/**` changes and `main` |
| `test/e2e/v1-acceptance-gate.sh` | Five core end-to-end acceptance stories; missing tools `SKIP` on GitHub-hosted runners and full coverage requires a self-hosted runner | Scheduled and manual `e2e.yml` workflow (host-dependent) |

## Forward-only SQLite migrations

All queue, secrets metadata, and execution state lives in `exocomp.db` and evolves strictly
forward through embedded SQL files under `internal/store/migrations/`, tracked via SQLite
`PRAGMA user_version` (`internal/store/migrate.go`).

- Every migration runs inside a single transaction; a failure rolls back and stops startup.
- Opening a database whose `PRAGMA user_version` is newer than the binary's latest embedded
  migration returns an error instead of attempting a downgrade.
- Production rollbacks restore the mandatory pre-upgrade snapshot taken by `exocomp upgrade`
  (see [Upgrade and rollback](upgrade.md) and [Schema migrations](../contribution/migrations.md)).

## Pinned `schema_version: 1` wire envelope

The CLI (`--output json`), HTTP `/api/v1`, and MCP-over-HTTP faces share one `internal/wire`
envelope carrying `"schema_version": 1` ([Decision 0014](../decisions/0014-agent-facing-surface.md)):

```json
{ "schema_version": 1, "kind": "job.list", "data": [ … ] }
{ "schema_version": 1, "kind": "error", "error": { "code": "…", "message": "…", "hint": "…" } }
```

- `schema_version` is pinned at `1`. Additive fields may be added while existing fields and
  meanings hold; any incompatible shape change requires bumping `schema_version`.

## Criteria before `1.0`

Per [Decision 0022](../decisions/0022-pre-1.0-release-line.md), passing the internal five-story
acceptance bar does not automatically confer `1.0`; external compatibility is an explicit future
commitment. Before tagging `1.0.0`, this project's proposed compatibility scope covers:

- the CLI `--output json`, `/api/v1`, and MCP wire contracts (`schema_version`),
- on-disk SQLite schema migrations, `exocomp upgrade` / `rollback`, and disaster-recovery formats,
- documented operator configuration, unit files, and container interfaces.
