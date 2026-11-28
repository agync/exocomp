# exocomp

[![exocomp.dev](https://img.shields.io/badge/site-exocomp.dev-blue)](https://exocomp.dev/) [![Documentation](https://img.shields.io/badge/docs-exocomp.dev%2Fdocs-blue)](https://exocomp.dev/docs/) [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/agync/exocomp)

**Self-hosted AWX + Terraform Cloud in one binary.**

`exocompd` is a single static Go binary (`CGO_ENABLED=0`) that runs Ansible playbooks and
OpenTofu plans behind one FIFO approval queue, a built-in SQLite HTTP state backend,
encrypted secrets, and restic backups. It delegates execution to pinned stock tools
(`ansible-core`, `opentofu`, `restic`, `sops`, `age`, `git`) with no external database.

- **Solo-homelab default (zero ceremony):** run one rootless container or systemd user
  unit with SQLite beside it—no Kubernetes, no Postgres, no Redis, and no identity
  provider required.
- **Small ops teams (2–10 admins):** use named bearer tokens to attribute token-authenticated
  jobs and enforce four-eyes non-self-approval when applies are gated by policy or
  `--require-approval` ([docs/guide/small-team.md](docs/guide/small-team.md)).
- **Regulated and airgapped environments:** run offline with zero telemetry, `age` sealing
  with optional additive OpenBao Transit auto-unseal, a published threat model
  ([docs/security/threat-model.md](docs/security/threat-model.md)), and a pinned bill of
  materials ([docs/sbom/bill-of-materials.md](docs/sbom/bill-of-materials.md)).

## What stays in Git vs. what lives in SQLite

| Layer | Stored in | Contents |
|---|---|---|
| **Git** | Your existing repositories | Playbooks, inventories (`inventory.yml`, `group_vars/`), OpenTofu modules, SOPS files, ansible-vault secrets, Makefiles |
| **SQLite** | `exocomp.db` (WAL mode) | FIFO job queue, built-in OpenTofu HTTP state backend + locks + serial history, approval ledger, schedules, host state |

Existing repositories stay intact—no proprietary database migration is required
([docs/guide/brownfield-adoption.md](docs/guide/brownfield-adoption.md)).

## What it looks like

| Web console | OpenTofu plan diff | Live job output |
|:---:|:---:|:---:|
| ![The web console](docs/design/assets/web/1a-shell-dashboard.webp) | ![An OpenTofu plan diff under decision](docs/design/assets/tofu/1b-plan-diff.webp) | ![A job's output tail](docs/design/assets/jobs/1c-job-log-tail.webp) |

| System and self-care | Phone approvals | Terminal UI |
|:---:|:---:|:---:|
| ![The four self-care legs](docs/design/assets/system/1a-system-desktop.webp) | ![A one-thumb approval on a phone](docs/design/assets/mobile/2e-approval-decision.webp) | ![The TUI home screen](docs/design/assets/tui/tui-home.webp) |

## What it combines

- **Ansible orchestration** — playbook and ad-hoc runs, standing and dynamic
  inventories, schedules, and `--check` drift detection with job history and live output.
- **OpenTofu orchestration** — plan-then-apply with saved plans gated by CEL policy;
  state lives in an OpenTofu HTTP backend backed by SQLite, removing MinIO/S3
  conditional-write dependencies and preserving version history.
- **Secret management** — an `age`-recipient → DEK → HKDF-subkey envelope. SOPS `age` keys
  travel in the job environment, while `ansible-vault` passwords are written to `0600`
  per-job private files removed on exit; secrets never reach logs, job events, or artifacts.
- **Backup and disaster recovery** — three-leg restic fan-out (NAS, S3-compatible, and
  an `age`-encrypted private git repo) plus optional Litestream WAL replication. The
  recovery key stays outside the restic repo so cold restore needs only stock tools such as
  `age`, `openssl`, `restic`, and `git` ([packaging/recovery.sh](packaging/recovery.sh)).
- **Reactive automation and drift** — webhooks (Alertmanager, Uptime Kuma, healthchecks,
  GitHub) normalized to one event shape, matched by sandboxed CEL rules, gated by
  cooldown/cap/dedup guardrails and single-use approval links before anything runs.

## Design properties

- **One queue, no side doors.** Every trigger — TUI, Web, CLI, schedule, webhook, or API
  call — enters the same SQLite-backed FIFO queue before execution so locks and guardrails
  are enforced centrally.
- **Single trust domain per daemon.** Operators on one `exocompd` share its
  infrastructure trust boundary; for cross-organisation isolation, run one instance per
  trust domain ([docs/guide/comparison.md](docs/guide/comparison.md)).
- **Exit codes decide.** Subprocess exit status determines success or failure; parsed
  output enriches the UI without overriding the verdict.
- **Sandboxed jobs, zero sudo.** Executor tiers `local` / `local-sandboxed` (default via
  `nono`) / `container`; a sandboxed job is denied `exocomp.db`, fleet keys, and
  privileged sockets. Nothing elevates with `sudo`.
- **Plain formats and minimal footprint.** Plain SQLite, plain restic repos, plain git
  bundles, plain `age` files, standard OpenTofu state. Binary size (~46 MB) and idle RSS
  (≤ 60 MB target, 80 MB ceiling) are checked in CI (`make budgets`).

## Interfaces

All faces are thin clients of one API:

- **TUI** (Bubble Tea) — local, or over SSH via a Wish listener.
- **Web** (`a-h/templ`, embedded in the binary) — desktop console plus a phone-friendly
  approval surface over a token-gated TLS listener.
- **CLI** — machine-readable with `--output json` over a stable envelope and documented
  exit-code taxonomy.
- **Remote CLI** — `exocomp login` and `--remote` drive another daemon over a tailnet
  with TOFU certificate pinning.
- **MCP over HTTP** — `POST /mcp` on the same listener exposes read and write verbs to
  coding agents behind scoped bearer tokens (`readonly`, `operator`, `approve`), subject
  to the same queue, sandbox, and approval gates.

## Quickstart

Build the static binary from source (Go 1.26+):

```sh
make build      # → bin/exocomp
make check      # fast gate: fmt, vet, lint, tidy, and -short tests
make check-race # full gate: fmt, vet, lint, tidy, and the race test suite
```

For production deployments, run `exocomp setup` and manage `exocomp serve` under a
systemd user service or the rootless Podman Quadlet units (with a Docker Compose
fallback). See [docs/operations/bootstrap.md](docs/operations/bootstrap.md),
[docs/guide/quickstart.md](docs/guide/quickstart.md), and
[packaging/recovery.sh](packaging/recovery.sh).

## Documentation

The `docs/` tree is the reference for everything else, rendered at
[exocomp.dev/docs](https://exocomp.dev/docs/):

- [docs/index.md](docs/index.md) — full documentation map.
- [docs/guide/brownfield-adoption.md](docs/guide/brownfield-adoption.md) — adopting
  existing Ansible and OpenTofu repositories incrementally.
- [docs/guide/small-team.md](docs/guide/small-team.md) — named tokens, four-eyes
  approvals, and small-team workflows.
- [docs/guide/comparison.md](docs/guide/comparison.md) — comparison with AWX,
  Semaphore, and Terraform Cloud / Atlantis, plus escape hatches.
- [docs/operations/release-stability.md](docs/operations/release-stability.md) — pre-1.0
  stability guarantees and upgrade posture.
- [docs/security/threat-model.md](docs/security/threat-model.md) — threat catalog
  (`T1`–`T37`), trust boundaries, and accepted residuals.
- [docs/sbom/bill-of-materials.md](docs/sbom/bill-of-materials.md) — pinned toolchain,
  licenses, and resource budgets.

## Security and Contributing

- **Security:** report vulnerabilities privately via GitHub Security Advisories rather
  than public issues. See [SECURITY.md](SECURITY.md).
- **Contributing:** commits are logical units with conventional titles; `docs/` moves in
  the same commit series as the code it describes. See [CONTRIBUTING.md](CONTRIBUTING.md)
  and [AGENTS.md](AGENTS.md).

## License and Support

[Apache License 2.0](LICENSE). Community-supported under
[`agync`](https://github.com/agync/exocomp) with zero telemetry.
