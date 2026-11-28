# exocomp

Homelab control plane: one rootless container holding one Go binary (`exocompd`) that
owns state, sequencing, keys, and recovery, shelling out to pinned tools
(ansible-core, opentofu, restic, sops, age, git) for everything else.

This file is the entrypoint and contract for every agent and human working here.
Start with `docs/index.md` for architecture, decision records, and operations.

## Invariants

Breaking any of these fails review, regardless of how good the change is otherwise.

1. One operational trust domain (a solo operator or a co-equal small ops team), one
   binary, no external database — ever. Solo zero-ceremony operation stays the default
   (no mandatory IdP, OIDC, or multi-token ceremony). The binary is both client and
   server; run it as a host service, a container, or a unit file, however the host is best
   kept. State is the SQLite file beside it, never a database someone else operates.
2. Nothing is stored in a bespoke format: plain SQLite, plain restic repos, plain git
   bundles, plain age files, standard tofu state.
3. Subprocess correctness is decided by exit codes only; parsed output enriches the UI.
4. Secrets never appear in logs, job events, docs, commits, or test fixtures.
5. Every execution path goes through the one job queue; guardrails live in the queue,
   not in configuration.
6. Nothing here runs sudo. Work needing elevation becomes an explicit request to the
   operator.
7. Disaster recovery never depends on a registry, a vendor, or this project's own code.
8. Docs move with the change: `docs/` is an OKF v0.2 bundle; update it in the same
   commit series as the code it describes.
9. Commits are logical units: conventional style, title <= 52 chars, terse body saying
   what the change does. No trailers. No `git add -A`. No meta-messages.
10. No AI slop: comments only for constraints the code cannot show; no marketing
    language anywhere; no filler prose in docs.
11. Parallel work happens in worktrees under `.worktrees/`; `main` stays linear
    (rebase then fast-forward; merge commits only for milestone integrations).
12. Automation over manual conformance: `make check` (fast, `-short`) gates every
    commit via the hooks; the full `make check-race` (`-race ./...`) gates CI
    and worktree merges. Hooks are declared in `.pre-commit-config.yaml`;
    activate once per clone with `pip install pre-commit && make hooks`.
13. Agent scratch lives in the brain: whenever `.agents/brain/` exists, session
    documents (plans, specs, inbox, tasks) go directly there, and any
    agent-specific scratch under its own directory (e.g.
    `.agents/brain/.opencode/`). `/tmp` is for truly ephemeral throwaway only —
    never for session documents.

## Layout

```
AGENTS.md        this contract
.agents/         agents/ skills/ scripts/ workflows/ brain/ — automation lives here;
                 brain/specs holds specs for in-flight work; scripts/ holds the
                 local-hook helpers (see .pre-commit-config.yaml)
docs/            OKF v0.2 bundle: index.md, log.md, decisions/, architecture/,
                 design/, operations/, sbom/, contribution/
cmd/exocomp/     the single cobra binary (`exocompd` = alias for `exocomp serve`)
internal/        service, api, queue, secrets, executor, tui, web
api/             OpenAPI 3.1 spec + typed client package (the monorepo seam; created in M2)
packaging/       Containerfile, quadlet, compose, recovery.sh (separately versioned)
test/lima/       Fedora lima templates for dummy managed nodes + smoke tests
```

## Working here

- Read `docs/index.md` before changing architecture-relevant code; if docs and code
  disagree, code wins and the correction lands in `docs/log.md`.
- Verification before completion: run the check, paste the output, then claim done.
- Decision records capture decisions with consequences; one record per file under `docs/decisions/`.
- See [docs/contribution/index.md](docs/contribution/index.md) for the full
  contribution guide.
- The design system: root DESIGN.md (machine tokens) + docs/design/INVARIANTS.md
  (philosophy, hard rules) + docs/design/DESIGN.md (components). Changes to
  surfaces keep both themes and the invariants.
