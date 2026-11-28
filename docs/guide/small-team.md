---
type: Guide
title: "Small-team governance and sizing"
description: "Per-admin named tokens, four-eyes approval enforcement, actor attribution boundaries, and sizing exocomp for 10 to 200 managed hosts."
status: stable
tags: [guide, team, governance, tokens, approvals, sizing]
---

# Small-team governance and sizing

exocomp preserves zero-ceremony solo operation while giving small infrastructure teams (2–10 operators managing 10–200 hosts) named credentials, four-eyes approval gates, and predictable resource sizing without adding an external database or identity provider.

## Per-admin named bearer tokens

Mint a dedicated named token for each administrator and automation client rather than sharing one `web` token. Tokens are argon2id-hashed at rest and checked before any store read on `/api/v1` and `/mcp` ([Decision 0009](../decisions/0009-lan-access-tokens.md)).

| Scope | Web UI | `/api/v1` & `/mcp` | Intended holder |
|---|---|---|---|
| `readonly` | Read dashboards, jobs, logs, events | All `GET` routes, `check probe`, read MCP tools | Observers, monitoring, read-only coding agents |
| `operator` | Reads, job launches, source/secret/schedule edits, approve *others'* runs | Enqueue jobs, source/secret/run-secret/schedule/rule writes; **cannot** decide approvals on `/api/v1` or `/mcp` | Day-to-day admins, CI pipelines |
| `approve` | Reads and approval decisions | Reads (`GET` + `/approvals/{id}/plan`) and `POST /api/v1/approvals/{id}/decision` / `approve_job` | Second-pair-of-eyes reviewers, phone companion |

(`--scope host` with `--host <hostname>` is reserved for host-initiated self-service requests.)

### Token lifecycle commands

Run token management commands on the daemon host (with `--local` if that host also has a default remote in `hosts.toml`):

```bash
# Mint an operator token for an admin with a 90-day expiry (--qr=false skips terminal QR):
exocomp token new alice --scope operator --expires 2160h --qr=false

# Mint a separate approval token for remote CLI / mobile / MCP review:
exocomp token new bob-approve --scope approve --expires 2160h

# Mint a read-only token for an observer or audit script:
exocomp token new carol-ro --scope readonly --expires 2160h --qr=false

# Inspect active tokens, prefixes, expiry, and last-used timestamps (--all includes revoked):
exocomp token list
exocomp token list --all

# Offboard an admin immediately (kills browser sessions and ends open SSE streams):
exocomp token revoke alice

# Reissue a secret while keeping the same token ID, name, scope, and audit continuity:
exocomp token rotate alice --expires 2160h
```

`--expires` defaults to `0` (never expires), so set an explicit duration such as `720h` or `2160h` for team credentials. Revoked token names stay reserved so historical ledger attribution remains unambiguous; `exocomp token rotate <name>` is the only way to reissue a revoked name.

## Four-eyes approval model

When an OpenTofu plan policy triggers `require_approval`, or a playbook or ad-hoc run carries `--require-approval`, the job waits in `awaiting_approval` until settled or until the approval TTL expires (fail-closed: expired approvals reject automatically).

### `decidedBySelf` enforcement (`403 Forbidden`)

Every token-authenticated job enqueue records the initiating principal (`ActorKind: "token"`, `ActorName: <token-name>`, `Face: "web" | "api" | "mcp"`) in the job's event ledger. When an approval decision arrives — whether from the browser form (`POST /approvals/{id}/decide`) or the machine API (`POST /api/v1/approvals/{id}/decision`, including `exocomp approval decide --remote` and MCP `approve_job`) — the server evaluates `decidedBySelf(jobID, identity)`:

- If the caller's token name matches the job actor's token name, the daemon refuses with **`403 Forbidden`** (`this token asked for the gated job; it may not decide its own approval`).
- On `/api/v1` and `/mcp`, `operator` tokens cannot decide *any* approval at all (`canApprove` requires `approve` scope), forcing a separate `approve`-scoped token even for independent runs.
- In the browser UI, an `operator`-scoped admin can approve another admin's gated job, but never their own.
- Approved jobs record the decider (`web:<name>` or `api:<name>`) alongside the original requester on the job ledger.

### Operational boundaries to account for

Keep these shipped boundaries in mind when relying on attribution and separation of duty ([Threat model](../security/threat-model.md)):

- **Local daemon-host CLI runs have no token actor**: Commands run directly on the daemon host without a remote token record no `token` actor, so `decidedBySelf` does not block local CLI approval. Restrict direct shell access on the daemon host to break-glass administration.
- **Shared `ssh-serve` operator posture**: `exocomp ssh-serve --listen <addr> --authorized-keys <file>` authenticates against one shared `authorized_keys` file and opens an in-process TUI with full local operator authority (`T37`). Every accepted SSH session shares the same unattributed operator posture with no Decision 0009 token scopes and no `decidedBySelf` check. For team governance, use the TLS web UI and `exocomp login` with named tokens, and keep `ssh-serve` for single-operator or break-glass use.
- **Config mutations outside the job ledger**: Creating schedules or rules records `created_by` (`token <name> via api`), and source/secret/run-secret writes via `/api/v1` log the token name in the daemon log, whereas check, netgroup, silence, and mute writes via `/api/v1` or MCP do not write a store actor row.
- **Token-name reuse**: `decidedBySelf` compares token names; rotating a revoked token name reuses that principal name.

## Sizing for 10–200 hosts beyond Pi defaults

Running solo on a 4 GB Raspberry Pi 4 or N100 requires no tuning: `exocompd` idles at ~32 MB RSS (46 MB binary, CI ceiling 80 MB; [Bill of materials](../sbom/bill-of-materials.md)), and the shipped Quadlet unit sets `MemoryMax=1.5G` for that target hardware.

As a team scales to 10–200 managed hosts, the memory consumers are **Ansible worker forks and OpenTofu providers**, not `exocompd` itself:

- **Queue concurrency**: `exocomp serve` runs `serveWorkers = 4` concurrent worker goroutines (`cmd/exocomp/serve.go`), draining up to four jobs on distinct concurrency keys simultaneously while serializing jobs that share a workspace or concurrency key.
- **Host RAM and `MemoryMax`**: For 10–50 hosts, budget 4–8 GB host RAM; for 50–200 hosts with parallel Ansible runs or higher `forks` in `ansible.cfg`, budget 8–16 GB RAM and raise `MemoryMax=` in `~/.config/containers/systemd/exocomp.container` (for example `MemoryMax=4G` or `MemoryMax=8G`), then run `systemctl --user daemon-reload && systemctl --user restart exocomp`.
- **Per-job cgroup caps**: To prevent one heavy playbook or provider init from crowding out other queued runs on a shared control host, register a cap profile with `exocomp runner add` (`--memory-max`, `--cpu-quota`) and pass `--runner <name>` on local-sandboxed runs (container-built runners are deferred; `--runner` enforces cgroup limits on the host).
- **Storage**: Keep `/var/lib/exocomp` on local SSD/NVMe so SQLite WAL writes and per-source `cache/` trees (`uv` virtualenvs, Galaxy collections, OpenTofu provider mirrors) stay fast.
- **Separate trust boundaries cleanly**: exocomp remains single-tenant by design with zero external database overhead. When you need hard isolation between separate teams or clients, run separate ~32 MB `exocompd` instances rather than packing untrusted tenants into one store.

Related: [Adopting exocomp on existing infrastructure](brownfield-adoption.md) · [Comparing exocomp with alternatives](comparison.md) · [The `/api/v1` operator surface](../operations/api.md) · [Bill of materials](../sbom/bill-of-materials.md).
