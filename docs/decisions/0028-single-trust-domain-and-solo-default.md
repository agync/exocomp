---
type: Decision
title: "Decision 0028 — Single operational trust domain and solo default"
description: "Invariant 1 covers either a solo operator or one co-equal small ops team sharing an infrastructure trust domain, while solo zero-ceremony use remains the default."
status: stable
tags: [decision, trust-domain, governance, auth]
---

# Decision 0028 — Single operational trust domain and solo default

Status: accepted · 2026-11-28

## Context

exocomp began with a solo homelab framing ("one operator, one container, no external
database"). In practice, small organisations and co-equal operations teams (roughly 2–10
admins managing 10–200 hosts) face the same operational constraints: a single infrastructure
trust domain, rootless single-binary deployment, no separate database server to run, and
deterministic disaster recovery.

Meanwhile, the codebase already ships the multi-admin primitives a small co-equal team needs:

- Locally minted scoped bearer tokens (`operator`, `readonly`, `approve`) with TLS by default
  and session invalidation on revoke ([Decision 0009](0009-lan-access-tokens.md)).
- Per-token job attribution (`service.Actor`) recorded on the append-only job ledger (`job_event`)
  and schedule/rule creator tracking (`created_by`), without ever logging secret token bytes.
- Four-eyes approval enforcement (`decidedBySelf`), returning HTTP `403 Forbidden` when the token
  that enqueued a gated job attempts to approve or reject it, paired with disjoint `operator`
  and `approve` scopes on `/api/v1` and MCP ([Decision 0014](0014-agent-facing-surface.md)).

Without an explicit record, "one operator" reads as excluding small teams, while adding team
features risks drifting toward mandatory IdP/OIDC or multi-tenant complexity that breaks solo
homelab operation.

## Decision

**Invariant 1 defines one operational trust domain — either one solo operator or one co-equal
trusted small ops team (roughly 2–10 admins, 10–200 hosts) sharing an infrastructure trust domain —
not multi-tenant isolation between mutually untrusted teams. Solo zero-ceremony operation
remains the durable UX default.**

1. **Trust-domain scope.** All `operator`-scope principals on one `exocomp` instance belong to
   the same infrastructure trust domain. Mutually untrusted teams or tenants isolate by running
   separate `exocomp` instances (one binary + SQLite store per trust domain), never via
   multi-tenant RBAC inside one instance.
2. **Solo zero-ceremony default.** Single-operator homelab use requires no IdP, no OIDC server,
   no external database (Postgres), and no mandatory multi-token ceremony for local setup or
   everyday runs. Local CLI writes pass a zero `service.Actor` (`local CLI operator`) and remain
   unchanged.
3. **Team accountability and four-eyes guardrails.** Small teams sharing a trust domain mint
   per-admin or per-agent tokens via `exocomp token new <name> --scope operator|readonly|approve`.
   Write paths attribute enqueued jobs via `service.Actor` (`ActorKindToken` with token name and
   face) in `job_event`, and `decidedBySelf` blocks any token from approving its own gated job
   with HTTP `403`.
4. **`operator` token shared-trust honesty.** Consistent with
   [Decision 0027](0027-credential-plane-over-the-api.md) and the
   [threat model](../security/threat-model.md), an `operator` token is trusted across the
   shared domain: it can run plays, `tofu`, and unsandboxed `shell` schedules/rules as the
   daemon user, bind operator-sealed secrets into runs, and manage secrets in the browser.
   Source, secret, and run-secret writes log the token name to daemon logs rather than ledger
   rows; `check_*` and `netgroup_*` writes remain unattributed, as documented in
   [the threat model](../security/threat-model.md). Mint `operator` tokens only for principals
   trusted with the domain's credentials and hosts.

## Consequences

- `AGENTS.md` Invariant 1 and the opening trust-boundary framing in
  [threat-model.md](../security/threat-model.md) state "one operational trust domain" while
  keeping multi-tenant isolation and hostile operators out of scope.
- Any proposal that adds team-facing features must preserve zero-ceremony solo bootstrap and
  everyday local CLI execution without external auth or database dependencies.
