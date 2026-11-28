---
type: Guide
title: "Adopting exocomp on existing infrastructure"
description: "Incremental adoption for existing Ansible and OpenTofu repositories: Git vs. SQLite split, signed sources, Vault and SOPS keys, state-only OpenTofu, remote CLI Makefiles, and a 30-minute lab trial."
status: stable
tags: [guide, adoption, brownfield, ansible, opentofu, sops]
---

# Adopting exocomp on existing infrastructure

You do not need to rewrite playbooks, restructure OpenTofu modules, or abandon Git-based `Makefile` workflows to adopt exocomp. Repositories stay in Git; exocomp layers on queued execution, Landlock sandboxing, age-sealed credentials, encrypted OpenTofu state, and verified backups one piece at a time.

## Git vs. SQLite: what lives where

| Kept in Git (registered `exocomp source`) | Stored in SQLite (`exocomp.db` + `keyring.age`) |
|---|---|
| Ansible playbooks, roles, `ansible.cfg` | FIFO job queue and append-only job event logs |
| Static and dynamic inventory definitions | Cron schedules and CEL reactive event rules |
| `requirements.yml`, `requirements.txt`, `pyproject.toml` | OpenTofu CEL plan policies and pending approvals |
| OpenTofu `.tf` HCL and `.terraform.lock.hcl` | Encrypted OpenTofu HTTP state (`tf_states`) and locks |
| SOPS-encrypted files (`.sops.yaml`, `*.sops.yml`) | Age-sealed secrets and `run-secret` env bindings |
| Ansible Vault-encrypted `group_vars` / `host_vars` | Pinned `known_hosts`, deploy keys, and API tokens |

Git remains the source of truth for declarative infrastructure code and encrypted repo variables; SQLite and the age keyring hold only runtime state, audit history, and sealed operational secrets.

## Onboarding an existing Ansible repository

### 1. Register the repository as a signed Git source

Register the existing repository with `exocomp source add`. When verifying commits or tags before a sync advances the checkout, pair `--signed` with `--allowed-signers` (or repeatable `--signer '<principal> <type> <key>'` flags):

```bash
exocomp source add infra \
  --url git@forge.example:ops/infra.git \
  --ref main \
  --signed \
  --allowed-signers /etc/exocomp/allowed_signers
```

`--signed` fails closed at registration if no signers are given — exocomp verifies signatures against its own stored signers and never falls back to host `~/.gitconfig` trust. The command prints a generated ed25519 deploy key; add it to your forge as a read-only deploy key, then clone and pin the ref:

```bash
exocomp source sync infra
```

Python manifests (`requirements.txt` or `pyproject.toml`) and Galaxy `requirements.yml` at the source root resolve automatically into isolated per-source caches under `cache/` ([Sources and inventory](sources.md#dependency-management-in-sources)). Runs with `--source infra` execute from the checkout root, so your existing `./ansible.cfg` and relative `inventory` or `roles_path` settings apply as written.

### 2. Wire Ansible Vault passwords and `SOPS_AGE_KEY`

- **Single derived vault password (`--vault-project`)**: If you are adopting exocomp's envelope derivation for a new or migrated vault, pass `--vault-project <name>`. exocomp derives the password via HKDF and passes `--vault-id exocomp@<private-file>` inside the job's private directory.
- **Multiple existing `--vault-id` passwords**: The executor driver supports multiple `--vault-id label@file` entries internally, though `exocomp playbook run` does not yet expose a multi-vault CLI flag. For brownfield repositories that already encrypt `group_vars` with multiple existing vault passwords (such as `dev` and `prod`), seal each password as a secret, bind them to environment variables, attach the binding as the source default, and read those variables from a repo script named in `ansible.cfg` (`vault_identity_list`):

  ```bash
  printf '%s' "$VAULT_PASS_DEV" | exocomp secrets add vault/dev
  printf '%s' "$VAULT_PASS_PROD" | exocomp secrets add vault/prod
  exocomp run-secret add infra-vaults VAULT_PASS_DEV vault/dev
  exocomp run-secret add infra-vaults VAULT_PASS_PROD vault/prod
  exocomp source run-secrets infra infra-vaults
  ```

  In `ansible.cfg`, configure `vault_identity_list = dev@scripts/vault-dev.sh, prod@scripts/vault-prod.sh` where each helper script prints `"${VAULT_PASS_DEV}"` / `"${VAULT_PASS_PROD}"`. The checkout's scripts remain readable inside the sandbox, while secret bytes stay out of Git and out of `argv`.
- **SOPS with age keys**: Seal the age secret key (`AGE-SECRET-KEY-1...`), bind it to `SOPS_AGE_KEY`, and attach it to the source (`exocomp source run-secrets infra sops-env`). See [Using SOPS with age keys](secrets.md#using-sops-with-age-keys).

### 3. Existing SSH keys and inventories

If managed nodes do not yet trust exocomp's single fleet SSH key (`exocomp host onboard`), keep your existing controller key in a `0600` file outside both the checkout and the data directory (for example `/run/keys/infra-deploy`), reference it via `ansible_ssh_private_key_file` in inventory, and grant single-file read access per job:

```bash
exocomp playbook run playbooks/site.yml --source infra --ssh-identity /run/keys/infra-deploy
```

When driving runs over `--remote`, the daemon operator must allowlist that exact key path with `exocomp serve --allow-ssh-identity /run/keys/infra-deploy` ([Running the daemon](../operations/serve.md#read-grants-for-ssh-identity-files)).

## Low-risk OpenTofu step 1: `--state-only`

Before moving `tofu plan` and `tofu apply` into the daemon queue, adopt exocomp strictly as an encrypted, locked HTTP state backend (`Mode A`):

```bash
exocomp workspace add prod-dns --state-only
```

(`--address <host:port>` overrides the address recorded in `<data-dir>/state-backend.addr` when proxying the state backend; see [Driving a remote daemon](../operations/remote-access.md) and [Containers](../operations/containers.md#reaching-the-web-surface).)

`--state-only` prints a `backend "http"` block (carrying no bearer in HCL) and the `tofu init` command that supplies the derived bearer at init time:

```bash
tofu init -backend-config=<(exocomp workspace backend prod-dns --config)
```

To migrate an existing local or S3 state file into SQLite on first initialization, add `-migrate-state` to `tofu init`. Note that one exocomp workspace equals one state and one backend URL (`tofu workspace new` and `tofu workspace select` are unsupported; register a separate exocomp workspace per environment).

Your laptops and CI pipelines keep running `tofu plan` and `tofu apply` as before while exocomp handles state locking, version history (`exocomp workspace prune`), and restic backups. When you are ready for server-side plans, CEL policies, and approval gates, register the workspace directory with `--dir` (or migrate local state with `exocomp workspace adopt <name>`) and run `exocomp workspace plan` / `exocomp workspace apply`.

## Keeping existing `Makefile` workflows via `exocomp login`

Once `exocomp serve --web-addr` is reachable over TLS (Tailscale or LAN), existing `Makefile` targets on laptops and CI runners can enqueue jobs on the daemon without SSHing into the control host:

1. **Mint a scoped token on the daemon host** (pass `--local` if that host also has a default remote):

   ```bash
   exocomp --local token new laptop-ops --scope operator --expires 720h --qr=false
   ```

2. **Pin the daemon once from your workstation** (writes `~/.config/exocomp/hosts.toml` with mode `0600` and sets the first login as the default remote):

   ```bash
   exocomp login ops.example.internal:8642 --token exo_...
   ```

   In non-interactive CI runners, pass `--assume-yes` for first-time pinning, or set `EXOCOMP_REMOTE` and `EXOCOMP_TOKEN` in the environment. `--assume-yes` never overrides a changed TLS certificate fingerprint; a server re-key requires explicit `--replace-pin` after out-of-band verification.

3. **Keep `Makefile` targets concise**:

   ```makefile
   .PHONY: drift converge plan
   drift:
   	exocomp playbook run playbooks/site.yml --source infra --check --diff

   converge:
   	exocomp playbook run playbooks/site.yml --source infra

   plan:
   	exocomp workspace plan prod-dns
   ```

   Use daemon-side inputs (`--source`, registered `--inventory`, `-e key=val` rather than `-e @file`) and pass `--idempotency-key` in automated retries so retried requests do not enqueue duplicate jobs ([Driving a remote daemon](../operations/remote-access.md#what-does-not-cross-the-wire)).

## 30-minute lab trial

Run this end-to-end trial on a test Linux host or VM without touching production infrastructure:

1. **Minutes 0–5 — Initialize and start the daemon**:

   ```bash
   install -d -m 700 ~/.config/exocomp
   openssl rand -base64 32 > ~/.config/exocomp/host-key.passphrase
   chmod 600 ~/.config/exocomp/host-key.passphrase
   export EXOCOMP_HOST_KEY_PASSPHRASE_FILE=$HOME/.config/exocomp/host-key.passphrase

   exocomp setup
   exocomp serve --port 8643 --web-addr 127.0.0.1:8642 &
   exocomp token new lab-admin --scope operator --expires 168h --qr=false
   exocomp doctor
   ```

2. **Minutes 5–12 — Register an existing local repo and run `--check`**:

   ```bash
   exocomp source add lab-repo --path /srv/lab/ansible
   # Optional if the repo uses SOPS:
   # grep '^AGE-SECRET-KEY-' ~/.config/sops/age/keys.txt | exocomp secrets add sops/lab-age
   # exocomp run-secret add lab-sops SOPS_AGE_KEY sops/lab-age
   # exocomp source run-secrets lab-repo lab-sops

   exocomp playbook run playbooks/site.yml --source lab-repo --check --diff
   exocomp jobs list
   ```

3. **Minutes 12–20 — Trial `--state-only` OpenTofu state**:

   ```bash
   exocomp workspace add lab-tf --state-only
   # Paste the printed backend "http" block into a test OpenTofu directory, then:
   tofu init -backend-config=<(exocomp workspace backend lab-tf --config)
   tofu apply -auto-approve
   exocomp workspace list
   ```

4. **Minutes 20–25 — Pin the remote CLI via `exocomp login`**:

   ```bash
   exocomp login 127.0.0.1:8642 --token exo_...
   exocomp doctor
   exocomp playbook run playbooks/site.yml --source lab-repo --check
   ```

5. **Minutes 25–30 — Prove backup and restore**:

   `backup add-target`, `backup run`, and `backup drill` act on the local store, so pass `--local` once `hosts.toml` has a default remote:

   ```bash
   exocomp --local backup add-target --name lab-local --kind restic_local --uri /var/tmp/exocomp-lab-backup
   exocomp --local backup run --target lab-local
   exocomp --local backup drill --target lab-local
   ```

Related: [Sources and inventory](sources.md) · [Secrets and fleet keys](secrets.md) · [OpenTofu infrastructure](opentofu.md) · [Small-team governance and sizing](small-team.md).
