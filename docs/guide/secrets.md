---
type: Guide
title: "Secrets and fleet keys"
description: "The age envelope model, SOPS integration, run-secret bindings, and zero-leakage security invariants."
status: stable
tags: [guide, secrets, age, sops, encryption, security]
---

# Secrets and fleet keys

exocomp protects all credentials under a cryptographic envelope governed by Invariant 4: **Secrets never appear in logs, job events, docs, commits, or test fixtures**.

Values never render in web templates, TUI screens, JSON event logs, or error dumps.

## The age secrets envelope

At initialization, exocomp creates a root Data Encryption Key (DEK) wrapped by age identity keys (Decision 0003):

- **At rest**: The DEK is encrypted inside `keyring.age` on the data volume.
- **In memory**: The decrypted DEK is held in RAM and locked using `mlock` to prevent paging to swap.
- **Subkey derivation**: Operational passwords (such as Restic repository passwords, database encryption keys, and HMAC signatures) are derived deterministically using HKDF with domain-specific context strings.

## Managing secrets

Inspect secrets in the CLI:

```bash
exocomp secrets list
```

```
NAME              KIND       CREATED              CHANGED
cloudflare_token  bearer     2026-10-01 10:15:00  2026-10-10 14:20:00
nas_backup_pass   password   2026-09-15 08:00:00  never
```

In the Web UI, secrets are displayed as metadata-only cards with explicit change and removal controls:

<p><img src="../design/assets/web/1e-secrets.webp" alt="Secrets metadata interface"></p>

To add or update a secret:

```bash
# Seal a secret value from stdin:
echo -n "super-secret" | exocomp secrets add cloudflare_token

# Or mint a random secret:
exocomp secrets add nas_backup_pass --generate

# Replace an existing secret's sealed copy:
exocomp secrets replace cloudflare_token
```

Entering secret values reads from stdin or mints via `--generate`.

exocomp only rotates what it minted. A **generated** secret has no upstream
holder, so a replace mints a fresh random value — a true rotation. An
operator-supplied secret (a bearer token, a deploy key, an upstream database
password) is only **replaced**: exocomp swaps the sealed copy, but the old
credential stays live where it was issued, and revoking it there is your job.
The `rotate` verb remains an alias of `replace`.

## Binding run-secrets to jobs

To pass a secret into an Ansible playbook or command safely, bind it into a **run-secret set**:

```bash
exocomp run-secret add cert-env CF_TOKEN=cloudflare_token
```

Then attach the binding to your run:

```bash
exocomp playbook run playbooks/cert.yml \
  --source homelab \
  --run-secrets cert-env
```

A source whose runs always need the same binding can carry it as a default
(`exocomp source run-secrets homelab cert-env`); a run that passes its own `--run-secrets`
overrides it. See [Sources](sources.md#source-scoped-run-secrets-default).

During execution:
1. The executor stages the secret value into a RAM-backed `/dev/shm` session file or injects it directly into the process environment.
2. The executor's stream redactor scans all subprocess stdout and stderr streams against the active secret values, replacing any matched byte sequences with `[redacted · secret]`.
3. When the process terminates, the staging session is purged and overwritten in RAM immediately.

## Using SOPS with age keys

The base image ships pinned `sops` and `age` binaries, and Ansible sources can vendor the `community.sops` collection via `requirements.yml`. Because a Git source carries no untracked key files and a sandboxed job cannot read `~/.config/sops/age/keys.txt`, seal the age secret key in exocomp's envelope and inject it into the job environment as `SOPS_AGE_KEY` rather than keeping a plaintext `SOPS_AGE_KEY_FILE` on disk.

1. **Seal the age private key from stdin** (never pass key material on `argv`):

   ```bash
   # Generate a new key pair, print the public recipient, and seal the secret key:
   age-keygen | tee >(awk '/^# public key:/{print $4}' >&2) | grep '^AGE-SECRET-KEY-' | exocomp secrets add sops/homelab-age

   # Or import an existing age secret key line:
   grep '^AGE-SECRET-KEY-' ~/.config/sops/age/keys.txt | exocomp secrets add sops/homelab-age
   ```

2. **Bind the sealed key to `SOPS_AGE_KEY`** in a run-secret set:

   ```bash
   exocomp run-secret add sops-env SOPS_AGE_KEY sops/homelab-age
   ```

3. **Attach the binding to the source** so every playbook run, ad-hoc command, reactive rule, and scheduled play against that source inherits `SOPS_AGE_KEY` automatically (or pass `--run-secrets sops-env` per run to override):

   ```bash
   # Default binding for every run naming source "homelab":
   exocomp source run-secrets homelab sops-env

   # Or attach explicitly on a single run:
   exocomp playbook run playbooks/site.yml --source homelab --run-secrets sops-env
   ```

4. **Declare `community.sops` in the source's `requirements.yml`** so exocomp vendors the collection into `cache/collections/<source>/<hash>` ([Decision 0015](../decisions/0015-per-source-collections.md)):

   ```yaml
   collections:
     - name: community.sops
   ```

   Playbooks can then decrypt SOPS-encrypted files with `community.sops.sops` lookups or `community.sops.load_vars` (and `.sops.yaml` encryption rules stay in Git). At runtime `SOPS_AGE_KEY` lives only in that job's environment, the stream redactor scrubs any matched key bytes as `[redacted · secret]`, and no plaintext age key file touches disk or backups.
