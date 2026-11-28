---
type: Guide
title: "Comparing exocomp with alternatives"
description: "An architectural and operational comparison of exocomp against AWX/Ansible Tower, Semaphore UI, Terraform Cloud/Spacelift, and Atlantis, including when not to use exocomp."
status: stable
tags: [guide, comparison, evaluation, architecture]
---

# Comparing exocomp with alternatives

exocomp is a single-binary control plane for Ansible, OpenTofu, encrypted backups, and reactive automation. The comparison below states where it replaces heavier stacks and where another tool is the better fit.

## Feature and footprint comparison

| Dimension | exocomp | AWX / Ansible Tower | Semaphore UI | Terraform Cloud / Spacelift | Atlantis |
|---|---|---|---|---|---|
| **Runtime footprint** | ~32 MB idle RSS, 46 MB Go binary, ~618 MB container (with pinned toolchain) | Multi-container stack (web, task, receptor, DB, cache, EEs); 4–8+ GB RAM baseline | Go server (~50–150 MB RSS) plus external tool/venv setup | Managed SaaS control plane (or multi-service Enterprise stack) + worker pools | Single Go server (~50–200 MB RSS) + OpenTofu/Terraform binary + local PR clones |
| **Database / K8s needs** | Embedded pure-Go SQLite (WAL); zero external DB, zero K8s | PostgreSQL + Redis + Kubernetes (AWX Operator) or multi-node VM setup | MySQL, PostgreSQL, or embedded BoltDB | Vendor-operated (SaaS) or self-hosted K8s/VM cluster | Embedded BoltDB/disk; no external DB required |
| **OpenTofu state backend** | Built-in encrypted SQLite HTTP backend (`LOCK`/`UNLOCK`, serial history, `--state-only`) | None built-in | None built-in | Built-in managed remote state | None (delegates to S3, GCS, etc.) |
| **Approvals & four-eyes** | Built-in CEL plan policies, `--require-approval`, `approve`-scoped tokens, `decidedBySelf` `403`, ntfy push + Web/API/MCP | Workflow approval nodes with org/team RBAC | No built-in four-eyes plan policy gate | Sentinel/OPA policies + UI/VCS approvals | VCS pull-request reviews + `atlantis apply` PR comments |
| **AI agent gating** | Native `/mcp` + `/api/v1` with `readonly`/`operator`/`approve` scopes, `decidedBySelf`, CEL gates, `nono` Landlock sandbox | REST API; no native MCP server or Landlock job sandbox | REST API; no native MCP server or job sandbox | API/CLI; no native MCP server or Landlock job sandbox | Webhook/PR-driven; no native MCP server |
| **Cold disaster recovery** | 3-leg restic/age/Git backups + printed recovery card + standalone `recovery.sh` (no exocomp binary or registry; restic restore needs `age`, `openssl`, `restic`, and standard utilities; Git restore also needs `git`, `tar`, and `zstd` or `gzip`) | PostgreSQL dump + secret key + rebuild K8s/operator stack | DB/BoltDB backup + encryption key | Vendor-hosted state/audit export | Re-deploy server from config; state lives in external backend |

## Choosing the right fit

- **Semaphore UI** is simpler if you already operate MySQL/PostgreSQL, need only a lightweight web runner for Ansible/Terraform scripts, and do not want a built-in OpenTofu state backend, Landlock sandboxing, or cold DR tooling.
- **Terraform Cloud or Spacelift** fits organizations that standardize on SaaS control planes, multi-org RBAC, and deep VCS pull-request integration across dozens of teams.
- **exocomp** fits solo operators and small infrastructure teams (10–200 hosts) who want Ansible execution, OpenTofu HTTP state and plan policies, SOPS/Vault secret sealing, drift checks, and verified cold disaster recovery in one self-contained rootless container with zero database operations.

## When not to use exocomp

Do not force exocomp into roles it is explicitly built against:

- **Multi-tenant RBAC across untrusted organizations**: One `exocompd` instance is one trust domain. `operator`-scoped tokens share access to registered sources and sealed secrets, and there are no per-project ACLs or tenant namespaces. If untrusted groups must be isolated, run separate ~32 MB `exocompd` instances (one per boundary) or keep AWX / Spacelift.
- **PR-comment GitOps bots**: exocomp is driven by its queue, Web UI, remote CLI (`exocomp login`), API/MCP, and webhooks — it does not comment plan diffs onto GitHub or GitLab pull requests. If your workflow centers on `atlantis plan` and `atlantis apply` inside PR threads, use Atlantis or Spacelift.
- **1,000+ node runner fleets and elastic worker autoscaling**: `exocompd` runs jobs on one control host through one SQLite queue (`serveWorkers = 4`; remote container runner builds are deferred). If you need dozens of ephemeral runner pods fanning out across thousands of nodes simultaneously, use AWX on Kubernetes or a distributed CI runner fleet.

Related: [Adopting exocomp on existing infrastructure](brownfield-adoption.md) · [Small-team governance and sizing](small-team.md) · [Bill of materials](../sbom/bill-of-materials.md).
