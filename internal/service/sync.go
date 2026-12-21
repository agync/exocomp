package service

import (
	"context"
	"errors"
	"fmt"
	"os"

	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/source"
	"exocomp.dev/exocomp/internal/store"
)

// SecretOpener opens a sealed secret's plaintext. *secrets.Envelope and
// internal/web's Sealer both implement it.
type SecretOpener interface {
	OpenSecret(secrets.SealedSecret) ([]byte, error)
}

// ErrGitSync wraps failures returned by source.Sync so callers can distinguish
// git transport/verification errors (whose output may carry forge paths) from
// missing sources or unopenable keys.
var ErrGitSync = errors.New("git sync failed")

// SyncSource brings a git source checkout up to its configured ref (or
// refOverride when non-empty) under an exclusive advisory lock, updating the
// recorded sync row when the checkout changed or the stored ref/SHA differs.
func (s *Service) SyncSource(ctx context.Context, opener SecretOpener, name, refOverride string) (source.SyncResult, error) {
	src, err := s.store.SourceByName(ctx, name)
	if err != nil {
		return source.SyncResult{}, err
	}
	if src.Kind != store.SourceGit {
		return source.SyncResult{}, fmt.Errorf("%q is a %s source; only git sources sync (the tree is already present)", name, src.Kind)
	}

	loc, err := source.Resolve(s.dataDir, src.Kind, src.Name, src.URI, src.Writable)
	if err != nil {
		return source.SyncResult{}, fmt.Errorf("source sync: %w", err)
	}

	release, err := source.LockSync(ctx, loc.Root)
	if err != nil {
		return source.SyncResult{}, fmt.Errorf("source sync: lock: %w", err)
	}
	defer release()

	return s.syncSourceLocked(ctx, opener, src, loc.Root, refOverride)
}

func (s *Service) syncSourceLocked(ctx context.Context, opener SecretOpener, src store.Source, root, refOverride string) (source.SyncResult, error) {
	ref := src.Ref
	if refOverride != "" {
		ref = refOverride
	}

	opts := source.SyncOptions{Root: root, URL: src.URI, Ref: ref, Signed: src.Signed}
	if src.DeployKeySecret != "" {
		key, err := s.openSecret(ctx, opener, src.DeployKeySecret)
		if err != nil {
			return source.SyncResult{}, fmt.Errorf("source sync: deploy key: %w", err)
		}
		defer clear(key)
		opts.DeployKeyPEM = key
	}

	// Pin the forge's host key from the recorded known_hosts store (Decision 0010):
	// when the forge host has a recorded key, verify strictly; otherwise stay
	// trust-on-first-use so a first clone can proceed.
	if host := source.ForgeHost(src.URI); host != "" {
		khFile, cleanup, err := ForgeKnownHosts(ctx, s.store, host)
		if err != nil {
			return source.SyncResult{}, fmt.Errorf("source sync: known_hosts: %w", err)
		}
		defer cleanup()
		opts.KnownHostsFile = khFile
	}
	if src.Signed && src.AllowedSigners != "" {
		// Materialize allowed-signers outside the checkout so git clean -fdx
		// never wipes it and verify-tag/commit trusts these keys only.
		f, err := os.CreateTemp("", "exocomp-signers-*")
		if err != nil {
			return source.SyncResult{}, fmt.Errorf("source sync: allowed-signers: %w", err)
		}
		defer func() { _ = os.Remove(f.Name()) }()
		if _, err := f.WriteString(src.AllowedSigners); err != nil {
			_ = f.Close()
			return source.SyncResult{}, fmt.Errorf("source sync: allowed-signers: %w", err)
		}
		if err := f.Close(); err != nil {
			return source.SyncResult{}, fmt.Errorf("source sync: allowed-signers: %w", err)
		}
		opts.AllowedSignersFile = f.Name()
	}

	res, err := source.Sync(ctx, opts)
	if err != nil {
		return source.SyncResult{}, fmt.Errorf("source sync: %w: %w", ErrGitSync, err)
	}
	if !res.Skipped || src.LastSyncSHA != res.SHA || src.Ref != res.Ref {
		if err := s.store.RecordSourceSync(ctx, src.ID, res.Ref, res.SHA); err != nil {
			return source.SyncResult{}, fmt.Errorf("source sync: record: %w", err)
		}
	}
	return res, nil
}

// SyncSourceForRun syncs a named git source before a run when its auto_sync
// toggle is enabled. Empty names, missing sources, non-git sources, and sources
// with auto_sync disabled are no-ops returning synced=false, err=nil.
func (s *Service) SyncSourceForRun(ctx context.Context, opener SecretOpener, name string) (res source.SyncResult, synced bool, err error) {
	res, synced, release, err := s.SyncSourceForRunHold(ctx, opener, name)
	if release != nil {
		release()
	}
	return res, synced, err
}

// SyncSourceForRunHold syncs a named git source (when auto_sync is on) under an
// exclusive flock and downgrades it to a shared read lock on the same open file
// description before returning. For non-git or missing sources it returns a
// no-op release.
func (s *Service) SyncSourceForRunHold(ctx context.Context, opener SecretOpener, name string) (res source.SyncResult, synced bool, release func(), err error) {
	noop := func() {}
	if name == "" {
		return source.SyncResult{}, false, noop, nil
	}
	src, err := s.store.SourceByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return source.SyncResult{}, false, noop, nil
	}
	if err != nil {
		return source.SyncResult{}, false, noop, err
	}
	if src.Kind != store.SourceGit {
		return source.SyncResult{}, false, noop, nil
	}
	loc, err := source.Resolve(s.dataDir, src.Kind, src.Name, src.URI, src.Writable)
	if err != nil {
		return source.SyncResult{}, false, noop, fmt.Errorf("source sync: %w", err)
	}
	if !src.AutoSync {
		rel, err := source.LockRead(ctx, loc.Root)
		if err != nil {
			return source.SyncResult{}, false, noop, fmt.Errorf("source sync: lock: %w", err)
		}
		return source.SyncResult{}, false, rel, nil
	}
	lock, err := source.LockSyncHandle(ctx, loc.Root)
	if err != nil {
		return source.SyncResult{}, false, noop, fmt.Errorf("source sync: lock: %w", err)
	}
	res, err = s.syncSourceLocked(ctx, opener, src, loc.Root, "")
	if err != nil {
		lock.Release()
		return source.SyncResult{}, false, noop, err
	}
	if err := lock.DowngradeToRead(ctx); err != nil {
		lock.Release()
		return source.SyncResult{}, false, noop, fmt.Errorf("source sync: lock: %w", err)
	}
	return res, true, lock.Release, nil
}

func (s *Service) openSecret(ctx context.Context, opener SecretOpener, name string) ([]byte, error) {
	row, err := s.store.GetSecret(ctx, name)
	if err != nil {
		return nil, err
	}
	sealed := secrets.SealedSecret{
		Name:       row.Name,
		Kind:       row.Kind,
		Nonce:      row.Nonce,
		Ciphertext: row.Ciphertext,
	}
	if opener != nil {
		return opener.OpenSecret(sealed)
	}
	if s.dataDir == "" {
		return nil, errors.New("envelope is not available on this surface")
	}
	env, err := secrets.Open(s.dataDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = env.Close() }()
	return env.OpenSecret(sealed)
}

// ForgeKnownHosts materializes the recorded host keys for one forge host into a
// temporary known_hosts file for a sync's ssh transport, returning the path and
// a cleanup. An unrecorded host returns an empty path and a no-op cleanup.
func ForgeKnownHosts(ctx context.Context, st *store.Store, host string) (string, func(), error) {
	noop := func() {}
	rows, err := st.ListKnownHosts(ctx)
	if err != nil {
		return "", noop, err
	}
	var forge []store.KnownHost
	for _, kh := range rows {
		if kh.Host == host {
			forge = append(forge, kh)
		}
	}
	if len(forge) == 0 {
		return "", noop, nil
	}
	f, err := os.CreateTemp("", "exocomp-knownhosts-*")
	if err != nil {
		return "", noop, err
	}
	cleanup := func() { _ = os.Remove(f.Name()) }
	if _, err := f.WriteString(store.RenderKnownHosts(forge)); err != nil {
		_ = f.Close()
		cleanup()
		return "", noop, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", noop, err
	}
	return f.Name(), cleanup, nil
}
