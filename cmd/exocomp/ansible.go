package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"exocomp.dev/exocomp/internal/deps"
	"exocomp.dev/exocomp/internal/executor"
	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/service"
	"exocomp.dev/exocomp/internal/source"
	"exocomp.dev/exocomp/internal/store"
)

// vaultPurpose is the HKDF purpose the ansible vault password is derived
// under; the project name is the derivation id.
const vaultPurpose = "ansible-vault"

// newAnsibleDriver builds the driver one ansible job runs through, and returns
// the plaintexts that run's redactor must scrub on top of the sealed secrets.
// Whoever runs the job — the CLI draining its own queue or the daemon claiming
// the row — derives the vault password here and nowhere else, so the two
// cannot drift apart. An empty project runs without a vault password.
func newAnsibleDriver(dataDir string, env *secrets.Envelope, vaultProject string,
	runSecrets executor.RunSecrets, inventoryArtifact string, venv deps.Venv,
	collections deps.Collections,
	extraVars map[string]string, tolerateUnreachable bool,
	captures []executor.AnsibleCapture, sealer executor.OutputSealer,
	caps executor.Caps, extraOpts ...func(*executor.AnsibleOptions)) (executor.Driver, [][]byte, error) {
	opts := executor.AnsibleOptions{
		VaultID:             executor.DefaultVaultID,
		CollectionsPath:     ansibleCollectionsPath(dataDir, collections),
		RunSecrets:          runSecrets,
		InventoryArtifact:   inventoryArtifact,
		ExtraVars:           extraVars,
		TolerateUnreachable: tolerateUnreachable,
		// A bootstrap play's declared captures are sealed after a successful run.
		// The sealer is nil for every other play, which drops any capture — the
		// fail-safe direction (internal/executor/ansible.go: captureActive).
		Captures:     captures,
		OutputSealer: sealer,
	}
	for _, fn := range extraOpts {
		if fn != nil {
			fn(&opts)
		}
	}
	// A source that declared Python dependencies runs inside its per-source uv
	// venv (Decision 0011): the venv's ansible-playbook, interpreter, and PATH. A
	// zero venv leaves the driver on the image toolchain.
	applyVenv(&opts, venv)
	if env == nil || vaultProject == "" {
		drv, err := ansibleTierDriver(dataDir, opts, caps)
		return drv, nil, err
	}

	derived := env.Derive(vaultPurpose, vaultProject)
	password := []byte(base64.StdEncoding.EncodeToString(derived))
	opts.VaultPassword = password
	drv, err := ansibleTierDriver(dataDir, opts, caps)
	return drv, [][]byte{derived, password}, err
}

// ansibleJobDriver runs a queued ansible job the daemon claimed. The password
// is deliberately absent from the job row, so the driver is rebuilt per job
// from the vault project the row names.
type ansibleJobDriver struct {
	store   *store.Store
	env     *secrets.Envelope
	dataDir string
}

// Run implements executor.Driver.
func (d ansibleJobDriver) Run(ctx context.Context, spec executor.Spec, sink executor.EventSink) (executor.Result, error) {
	job, err := d.store.GetJob(ctx, spec.JobID)
	if err != nil {
		return executor.Result{}, err
	}

	release, err := syncSourceBeforeRun(ctx, d.store, d.env, d.dataDir, job.Args.Source, func(msg string) {
		sink.Emit(executor.Event{Ts: time.Now().UTC(), Level: executor.LevelSystem, Msg: msg})
	})
	if err != nil {
		if errors.Is(err, service.ErrGitSync) {
			slog.Error("ansible: source sync failed", "job", spec.JobID, "source", job.Args.Source, "err", err.Error())
			return executor.Result{}, fmt.Errorf("source sync: %q failed; check the daemon log", job.Args.Source)
		}
		return executor.Result{}, err
	}
	defer release()

	runSecrets, secretPlain, err := resolveRunSecrets(ctx, d.store, d.env,
		job.Args.RunSecretBinding, job.Args.Inventory)
	if err != nil {
		return executor.Result{}, err
	}

	// A play whose argv names no inventory but whose job names a registered
	// static inventory resolves it by origin: tofu-materialized artifacts keep an
	// isolated copy in the run's private dir, whereas source-linked inventories
	// inject `--inventory <resolvedPath>` so group_vars/host_vars stay attached.
	var inventoryArtifact string
	spec.Argv, inventoryArtifact, err = resolveRunInventory(ctx, d.store, d.dataDir, spec.Argv, job.Args.Inventory)
	if err != nil {
		return executor.Result{}, err
	}

	// A provision chain's onboarding step pins each derived host's key before it
	// pushes the fleet key to it. It happens here because the driver is the
	// first place the hosts are known — they come from the inventory the apply
	// materialized, not from the command that defined the workflow. Any other
	// job is a no-op.
	if err := recordProvisionedHostKeys(ctx, d.store, job, inventoryArtifact, sink); err != nil {
		return executor.Result{}, err
	}

	// Resolve the per-source venv before the run (Decision 0011 vendoring step). A
	// failure fails the job: a run must not proceed against half-met deps.
	venv, err := resolveProjectVenv(ctx, d.dataDir, ansibleVenvAnchor(spec.Argv, job.Args.Dir, job.Args.Source))
	if err != nil {
		return executor.Result{}, err
	}
	if venv.Created {
		sink.Emit(executor.Event{Ts: time.Now().UTC(), Level: executor.LevelSystem,
			Msg: "resolved project deps into " + venv.Dir})
	}

	// Resolve the per-source ansible collections the same way (Decision 0015
	// vendoring step); the shared cache/collections dir stays as the fallback
	// when the source declares no requirements.
	collections, err := resolveSourceCollections(ctx, d.dataDir, ansiblePlaybookPath(spec.Argv))
	if err != nil {
		return executor.Result{}, err
	}
	if collections.Created {
		sink.Emit(executor.Event{Ts: time.Now().UTC(), Level: executor.LevelSystem,
			Msg: "resolved source collections into " + collections.Dir})
	}

	// A bootstrap play carries its capture declarations and workflow id on the
	// job's first-class Captures field; build the sealer that binds each capture
	// under ab:<workflow>. The play's own extra-vars are a separate field, so
	// nothing is stripped — the play never sees this wiring. A play with no
	// captures, or a driver with no envelope, gets a nil sealer and seals nothing.
	captures, workflow := bootstrapCaptureTargets(job.Args.Captures)
	var sealer executor.OutputSealer
	if len(captures) > 0 && d.env != nil {
		sealer = executor.AnsibleOutputSealer{Env: d.env, Store: d.store, Workflow: workflow}
	}

	caps, err := resolveRunnerCaps(ctx, d.store, job.Args.RunnerName)
	if err != nil {
		return executor.Result{}, err
	}

	var fleetSSHKey []byte
	if d.env != nil && len(spec.SSHIdentityFiles) == 0 && len(job.Args.SSHIdentityFiles) == 0 {
		row, err := d.store.GetSecret(ctx, fleetKeySecret)
		switch {
		case err == nil:
			if row.Kind != fleetKeyKind {
				return executor.Result{}, fmt.Errorf("fleet ssh key %q has kind %q, want %s",
					fleetKeySecret, row.Kind, fleetKeyKind)
			}
			pt, err := d.env.OpenSecret(secrets.SealedSecret{
				Name: row.Name, Kind: row.Kind, Nonce: row.Nonce, Ciphertext: row.Ciphertext,
			})
			if err != nil {
				return executor.Result{}, fmt.Errorf("open fleet ssh key %q: %w", fleetKeySecret, err)
			}
			fleetSSHKey = pt
			defer clear(fleetSSHKey)
		case !errors.Is(err, store.ErrNotFound):
			return executor.Result{}, err
		}
	}

	knownHostsRows, err := d.store.ListKnownHosts(ctx)
	if err != nil {
		return executor.Result{}, err
	}
	knownHosts := store.RenderKnownHosts(knownHostsRows)

	drv, derived, err := newAnsibleDriver(d.dataDir, d.env, job.Args.VaultProject, runSecrets, inventoryArtifact, venv, collections, job.Args.ExtraVars, job.Args.TolerateUnreachable, captures, sealer, caps, func(opts *executor.AnsibleOptions) {
		opts.FleetSSHKey = fleetSSHKey
		opts.KnownHosts = knownHosts
	})
	if err != nil {
		return executor.Result{}, err
	}
	material := append(derived, secretPlain...)
	if len(fleetSSHKey) > 0 {
		material = appendPEMMaterial(material, fleetSSHKey)
	}
	if len(material) == 0 {
		return drv.Run(ctx, spec, sink)
	}
	return drv.Run(ctx, spec, runSink{redactor: secrets.NewRedactor(material), next: sink})
}

// appendPEMMaterial adds the full PEM plus each non-trivial PEM line to the
// redactor's material: job output is scanned line by line, so a multi-line key
// would otherwise escape a whole-blob match. Short trailing padding/comment
// fragments (<12 bytes) are skipped to avoid scrubbing unrelated output tokens.
func appendPEMMaterial(material [][]byte, pemBytes []byte) [][]byte {
	material = append(material, pemBytes)
	for _, line := range bytes.Split(pemBytes, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) >= 12 {
			material = append(material, trimmed)
		}
	}
	return material
}

// syncSourceBeforeRun brings a git source checkout up to date when auto_sync is
// enabled and downgrades the exclusive sync lock to a shared read lock for the
// lifetime of the run. Non-git, missing, and empty source names return a no-op
// release without failing.
func syncSourceBeforeRun(ctx context.Context, st *store.Store, env *secrets.Envelope,
	dataDir, sourceName string, emit func(string)) (func(), error) {
	var opener service.SecretOpener
	if env != nil {
		opener = env
	}
	res, synced, release, err := service.New(st, dataDir, nil).SyncSourceForRunHold(ctx, opener, sourceName)
	if err != nil {
		return release, err
	}
	if synced && emit != nil {
		switch {
		case res.Skipped:
			emit(fmt.Sprintf("skipped sync for %s @ %s (commit locked)", sourceName, short(res.SHA)))
		case res.Ref == "":
			emit(fmt.Sprintf("synced default branch (%s) @ %s", res.ResolvedRef, short(res.SHA)))
		default:
			emit(fmt.Sprintf("synced %s @ %s", res.Ref, short(res.SHA)))
		}
	}
	return release, nil
}

// lockSourceRead acquires a shared advisory flock for a named git source
// without syncing, so hooks and pre-synced inline runs cannot race a concurrent
// git reset/clean. Non-git, missing, and empty source names return a no-op.
func lockSourceRead(ctx context.Context, st *store.Store, dataDir, sourceName string) (func(), error) {
	noop := func() {}
	if sourceName == "" {
		return noop, nil
	}
	src, err := st.SourceByName(ctx, sourceName)
	if errors.Is(err, store.ErrNotFound) {
		return noop, nil
	}
	if err != nil {
		return noop, err
	}
	if src.Kind != store.SourceGit {
		return noop, nil
	}
	loc, err := source.Resolve(dataDir, src.Kind, src.Name, src.URI, src.Writable)
	if err != nil {
		return noop, err
	}
	return source.LockRead(ctx, loc.Root)
}
