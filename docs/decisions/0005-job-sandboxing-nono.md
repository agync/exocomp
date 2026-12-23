---
type: Decision
title: "Decision 0005 — Job sandboxing: the `enforcing` tier via nono"
description: "Job sandboxing via nono's enforcing tier, so a job is denied every powerful local socket."
status: stable
tags: [decision, security, sandbox]
---

# Decision 0005 — Job sandboxing: the `enforcing` tier via nono

## Status

Accepted · 2026-08-21

## Context

Jobs execute through an `ExecutorDriver` interface with two tiers designed
([execution](../architecture/execution.md)):

- **`disabled`** — pinned tools in the image, subprocess boundary, per-job tmpfs, separate
  executor UID. The only topology bootstrap and DR require.
- **`container`** — per-job sibling containers, deferred post-v1.

The gap between them is real. Under `disabled`, a playbook — arbitrary code from a git repo —
shares a namespace with the mlocked DEK, the per-job ssh-agent, and the API socket. The
`container` tier closes that, but it costs `exocompd` a mounted podman socket (effectively
host-user power: the sensitive capability moves rather than disappears) and it puts
registry-pulled execution-environment images on the restore path.

## Decision

Adopt **nono** (Apache-2.0, Rust; Landlock on Linux, Seatbelt on macOS, seccomp
user-notification network filtering, unprivileged self-restriction — so it works under
rootless podman) as a middle tier.

**`enforcing` is the default executor on Linux**, secure-by-default: where the kernel
cannot enforce it, `serve` and `doctor` fail closed rather than run the fleet's jobs
unsandboxed (the `opportunistic` tier is the opt-in that degrades loudly instead).
Every job subprocess runs under `nono run --profile job-<kind>` with default-deny
filesystem:

| | Paths |
|---|---|
| Allowed | the job tmpfs, the repo checkout, the artifact dir, tool paths, provider and collection caches |
| Denied | `exocomp.db`, `host.key`, the keyring, other jobs' tmpfs, **the exocomp API socket, and any podman socket** |

Network is scoped per runbook kind: Ansible gets SSH to inventory hosts; OpenTofu gets
provider endpoints plus the `127.0.0.1` state backend.

Amended 2026-10-21: the dependency resolvers reach named package index hosts through
nono's filtering proxy instead of a port grant, because `uv` does not resolve names
through the system resolver. See [job sandboxing](../guide/sandbox.md#egress).

Amended 2026-10-21: a container that mounts the host resolver's socket for name resolution
puts a pathname socket where a job can name it. Under `linux.af_unix_mediation: "pathname"`
only `/run/systemd/resolve/io.systemd.Resolve` (connect-only) is granted, and only to
ansible and tofu runs when `/etc/nsswitch.conf` enables `resolve` and that socket exists.
See [containers](../operations/containers.md#resolving-host-names-under-the-sandbox)
and the [threat model](../security/threat-model.md).

Amended 2026-12-23: every job profile enables `linux.af_unix_mediation: "pathname"` via
`--profile` (nono has no CLI flag for it), making pathname `AF_UNIX` sockets default-deny
through seccomp user notification. Version floor raised to **≥ 0.81.0**, sha256-pinned like
restic (0.55.0 introduced pathname mediation; 0.63.0 #1096 trapped datagram `sendto`/
`sendmsg`; 0.65.0 #1210 fixed the IPC-fd deadlock; 0.78.0 #1902 fixed proxy-only pass-through
when off; 0.81.0 #2215 denied `io_uring` while mediation is active).

## Consequences

- Most of the `container` driver's privilege-separation prize is captured — arbitrary
  playbook code can no longer read the database or the keys — with **no podman socket
  handed to `exocompd` and no registry on the DR path**. Landlock is local, so sandboxing
  applies even during a restore.
- The `container` driver's remaining justification narrows to per-project execution
  environment versioning and hard per-job resource caps. It stays deferred.
- **The CVE lesson is the load-bearing part.** nono's CVE-2026-47128 was an escape via the
  user systemd D-Bus socket, fixed in 0.55.0. The escape class generalizes to *"a sandboxed
  process reaches a powerful local unix socket."* Every job profile turns on nono's
  `linux.af_unix_mediation: "pathname"` so ungranted pathname `AF_UNIX` sockets are
  default-deny via seccomp user notification (Landlock ABI 9 also added
  `LANDLOCK_ACCESS_FS_RESOLVE_UNIX`, which nono does not yet enforce). Jobs receive only the
  sockets they need: ansible gets its per-job `TMPDIR` (subtree bind+connect), ssh
  `ControlPath` (dir bind+connect), and its per-job fleet `ssh-agent` socket under
  `job.private` (subtree connect-only, only when active); tofu gets its per-job `TMPDIR`
  (dir bind+connect); both get `/run/systemd/resolve/io.systemd.Resolve` (connect-only)
  when `nsswitch.conf` uses `resolve` and that socket exists. `exocomp doctor` **asserts** all four denials against
  live targets — key read, abstract socket, pathname socket, and ungranted TCP — in both
  port and proxy egress modes. container-selinux's socket confinement remains a second,
  independent layer.

  Known limit: nono resumes *allowed* pathname sockets through seccomp user notification, so
  a multi-threaded process can race `sockaddr_un` on an allowed socket. *Denied* sockets are
  not affected (`EACCES` is returned before the kernel runs the syscall), so grants stay
  narrow. Recorded in [log.md](../log.md).
- `doctor` probes the Landlock ABI (network rules need ABI v4+, kernel ≥ 6.7); under the
  `opportunistic` tier it degrades **loudly** to plain `disabled` with a warning on older
  kernels — never silently — while the default `enforcing` tier fails closed instead.
- Landlock stacks with SELinux (stackable LSM; policies AND together). This is asserted in
  the enforcing CI job, not assumed.
- Fallback seam if the dependency sours: in-process `go-landlock` self-restriction applied
  between fork and exec — no new binary, filesystem-only, weaker network story, same
  profiles.
- nono's agent-oriented features (AGENTS.md signing, snapshot rollback, credential
  injection) are unused.
- Cost: profiles plus doctor probes ≈ 0.5 FTE-week inside the v1.0 hardening line; the
  [bill of materials](../sbom/bill-of-materials.md) gains one pinned ~10 MB binary.
