# Operator user guide

This guide walks through everyday homelab management with exocomp: managing Git sources, running Ansible playbooks, provisioning OpenTofu workspaces, chaining handoffs, binding sealed secrets, configuring reachability checks, and reacting to alerts.

All execution passes through the single audited job queue and runs under the `nono` sandbox tier.

## Getting started

| Guide | Covers |
|---|---|
| [Quickstart](quickstart.md) | 15-minute quickstart: image deploy via Quadlet, first-run wizard, and printing the printed recovery card |
| [Sources and inventory](sources.md) | Registering Git repositories, local directories, SSH fleet identities, and auto-onboarding hosts |

## Core workflows

| Guide | Covers |
|---|---|
| [Ansible automation](ansible.md) | Running playbooks, ad-hoc commands, host limits, extra vars, tags, `--check` drift detection, and `--egress` or source-default egress |
| [OpenTofu infrastructure](opentofu.md) | Managing workspaces, SQLite HTTP state backend, plan reviews, CEL plan policies, and state version history |
| [Provision-to-converge handoffs](handoffs.md) | Chaining OpenTofu apply to Ansible playbook execution in a single ledger workflow |
| [Secrets and fleet keys](secrets.md) | Age envelope encryption, SOPS integration, host identity keys, and sealed run-secret bindings |
| [Job sandboxing](sandbox.md) | nono tiers, default-deny grants, port-scoped egress (kind, source default, and per-run declaration), the `--privileged` opt-out, and operational limits |
| [Health checks and probes](checks.md) | Declaring target probes, CIDR network groups, reachability matrix, and check-triggered runs |
| [Reactive automation](reactive.md) | Webhooks, CEL event rule routing, push alerts, silence windows, and phone approval gates |

## Surfaces and companions

| Guide | Covers |
|---|---|
| [Mobile companion](mobile.md) | QR code pairing, ntfy push notifications, and one-thumb approval decisions on phone |
| [AI agent integration](agent-mcp.md) | Connecting coding agents (Claude, Cursor, Antigravity) to the `/mcp` endpoint with scoped bearer tokens |

## Adoption, teams, and evaluation

| Guide | Covers |
|---|---|
| [Adopting exocomp on existing infrastructure](brownfield-adoption.md) | Git vs. SQLite split, signed Ansible sources, Vault/SOPS keys, `--state-only` OpenTofu, remote `Makefile` workflows, and a 30-minute lab trial |
| [Small-team governance and sizing](small-team.md) | Per-admin named tokens, four-eyes `decidedBySelf` enforcement, actor attribution boundaries, and sizing for 10–200 hosts |
| [Comparing exocomp with alternatives](comparison.md) | Comparison against AWX, Semaphore UI, Terraform Cloud/Spacelift, and Atlantis, plus when not to use exocomp |
