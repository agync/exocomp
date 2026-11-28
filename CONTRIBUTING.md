# Contributing to exocomp

Read [AGENTS.md](AGENTS.md) for the repository contract and invariants, and [docs/contribution/index.md](docs/contribution/index.md) for the full developer manual.

## Local setup

Install git hooks once per clone:

```bash
pip install pre-commit && make hooks
```

## Verification gates

- **Fast per-commit gate:** `make check` — runs `gofmt`, `go vet`, `golangci-lint` (if installed), `go mod tidy -diff`, and `go test -short ./...`.
- **Full race gate:** `make check-race` — runs the full suite with `-race` (`go test -race ./...`); gates CI and merges to `main`.
- **Docs bundle:** any change under `docs/` must keep `okf validate docs && okf lint docs` at 0 errors and 0 warnings.

## Workflow and license

- Parallel work uses git worktrees under `.worktrees/`; `main` stays linear (rebase then fast-forward).
- Commits use conventional format with titles `<= 52` characters and no trailers.
- Contributions are licensed under the [Apache License 2.0](LICENSE).
