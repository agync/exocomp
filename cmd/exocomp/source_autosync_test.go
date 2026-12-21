package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/api"
	"exocomp.dev/exocomp/internal/executor"
	"exocomp.dev/exocomp/internal/hooks"
	"exocomp.dev/exocomp/internal/queue"
	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/service"
	"exocomp.dev/exocomp/internal/source"
	"exocomp.dev/exocomp/internal/store"
)

func cleanTestGitEnv() []string {
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
}

func runAutoSyncGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = cleanTestGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initAutoSyncRemote(t *testing.T, branch string) (remoteURL, workDir, sha string) {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	work := filepath.Join(t.TempDir(), "work")
	runAutoSyncGit(t, filepath.Dir(bare), "init", "--bare", "-b", branch, bare)
	runAutoSyncGit(t, filepath.Dir(work), "init", "-b", branch, work)
	if err := os.WriteFile(filepath.Join(work, "site.yml"), []byte("---\n- hosts: all\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runAutoSyncGit(t, work, "add", "site.yml")
	runAutoSyncGit(t, work, "commit", "-m", "v1")
	runAutoSyncGit(t, work, "remote", "add", "origin", "file://"+bare)
	runAutoSyncGit(t, work, "push", "-u", "origin", branch)
	return "file://" + bare, work, runAutoSyncGit(t, work, "rev-parse", "HEAD")
}

func pushAutoSyncCommit(t *testing.T, workDir, branch, marker string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workDir, "marker.txt"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
	runAutoSyncGit(t, workDir, "add", "marker.txt")
	runAutoSyncGit(t, workDir, "commit", "-m", marker)
	runAutoSyncGit(t, workDir, "push", "origin", branch)
	return runAutoSyncGit(t, workDir, "rev-parse", "HEAD")
}

func fakeAnsibleMarkerReader(t *testing.T, markerOut string) {
	t.Helper()
	binDir := t.TempDir()
	script := "#!/bin/sh\nif [ -f marker.txt ]; then cat marker.txt > " + markerOut + "; else echo missing > " + markerOut + "; fi\n"
	if err := os.WriteFile(filepath.Join(binDir, executor.AnsibleBinary), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func openAutoSyncFixture(t *testing.T) (*store.Store, *secrets.Envelope, string) {
	t.Helper()
	forceDisabledTier(t)
	dir := initForSource(t)
	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	env, err := secrets.Open(dir)
	if err != nil {
		t.Fatalf("open envelope: %v", err)
	}
	t.Cleanup(func() { _ = env.Close() })
	return st, env, dir
}

func jobEventMsgs(ctx context.Context, t *testing.T, st *store.Store, jobID int64) string {
	t.Helper()
	evs, err := st.ListJobEvents(ctx, jobID)
	if err != nil {
		t.Fatalf("list job events: %v", err)
	}
	var b strings.Builder
	for _, ev := range evs {
		b.WriteString(ev.Msg)
		b.WriteByte('\n')
	}
	return b.String()
}

func runDriverJob(ctx context.Context, t *testing.T, st *store.Store, env *secrets.Envelope, dir, srcName, root string) (store.Job, string) {
	t.Helper()
	drv := ansibleJobDriver{store: st, env: env, dataDir: dir}
	q := queue.New(st, drv, queue.Options{Workers: 1, PollInterval: 20 * time.Millisecond})
	job, err := q.Enqueue(ctx, queue.Spec{
		Runbook: "playbook", Kind: executor.KindAnsible, Trigger: "manual",
		Argv:   executor.AnsibleArgv(filepath.Join(root, "site.yml"), ""),
		Dir:    root,
		Source: srcName,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := q.Drain(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	final, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	return final, jobEventMsgs(ctx, t, st, job.ID)
}

func TestSourceAutoSyncBranchAdvancesBeforeRun(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	remoteURL, work, _ := initAutoSyncRemote(t, "main")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "infra", Kind: store.SourceGit, URI: remoteURL, Ref: "main", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.New(st, dir, nil).SyncSource(ctx, env, "infra", ""); err != nil {
		t.Fatal(err)
	}
	sha2 := pushAutoSyncCommit(t, work, "main", "v2-branch")

	loc, err := source.Resolve(dir, store.SourceGit, "infra", remoteURL, false)
	if err != nil {
		t.Fatal(err)
	}
	markerOut := filepath.Join(t.TempDir(), "marker.out")
	fakeAnsibleMarkerReader(t, markerOut)

	final, msgs := runDriverJob(ctx, t, st, env, dir, "infra", loc.Root)
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded (events: %s)", final.State, msgs)
	}
	wantMsg := "synced main @ " + short(sha2)
	if !strings.Contains(msgs, wantMsg) {
		t.Fatalf("events missing %q:\n%s", wantMsg, msgs)
	}
	got, err := os.ReadFile(markerOut)
	if err != nil || strings.TrimSpace(string(got)) != "v2-branch" {
		t.Fatalf("marker = %q (err=%v), want v2-branch", got, err)
	}
}

func TestSourceAutoSyncDefaultBranchTracksRemoteHead(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	remoteURL, work, _ := initAutoSyncRemote(t, "trunk")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "infra", Kind: store.SourceGit, URI: remoteURL, Ref: "", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	sha2 := pushAutoSyncCommit(t, work, "trunk", "v2-trunk")

	loc, err := source.Resolve(dir, store.SourceGit, "infra", remoteURL, false)
	if err != nil {
		t.Fatal(err)
	}
	markerOut := filepath.Join(t.TempDir(), "marker.out")
	fakeAnsibleMarkerReader(t, markerOut)

	final, msgs := runDriverJob(ctx, t, st, env, dir, "infra", loc.Root)
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded (events: %s)", final.State, msgs)
	}
	wantMsg := "synced default branch (trunk) @ " + short(sha2)
	if !strings.Contains(msgs, wantMsg) {
		t.Fatalf("events missing %q:\n%s", wantMsg, msgs)
	}
	got, err := os.ReadFile(markerOut)
	if err != nil || strings.TrimSpace(string(got)) != "v2-trunk" {
		t.Fatalf("marker = %q (err=%v), want v2-trunk", got, err)
	}
}

func TestSourceAutoSyncLockedCommitSkipsBrokenRemote(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	remoteURL, _, sha := initAutoSyncRemote(t, "main")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "pinned", Kind: store.SourceGit, URI: remoteURL, Ref: sha, AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.New(st, dir, nil).SyncSource(ctx, env, "pinned", ""); err != nil {
		t.Fatal(err)
	}
	// Break remote URL so any network fetch fails.
	remoteDir := strings.TrimPrefix(remoteURL, "file://")
	if err := os.RemoveAll(remoteDir); err != nil {
		t.Fatal(err)
	}

	loc, err := source.Resolve(dir, store.SourceGit, "pinned", remoteURL, false)
	if err != nil {
		t.Fatal(err)
	}
	markerOut := filepath.Join(t.TempDir(), "marker.out")
	fakeAnsibleMarkerReader(t, markerOut)

	final, msgs := runDriverJob(ctx, t, st, env, dir, "pinned", loc.Root)
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded (events: %s)", final.State, msgs)
	}
	wantMsg := "skipped sync for pinned @ " + short(sha) + " (commit locked)"
	if !strings.Contains(msgs, wantMsg) {
		t.Fatalf("events missing %q:\n%s", wantMsg, msgs)
	}
}

func TestSourceAutoSyncDisabledSkipsSync(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	brokenURL := "file://" + filepath.Join(t.TempDir(), "missing.git")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "manual", Kind: store.SourceGit, URI: brokenURL, Ref: "main", AutoSync: false, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	markerOut := filepath.Join(t.TempDir(), "marker.out")
	fakeAnsibleMarkerReader(t, markerOut)

	final, msgs := runDriverJob(ctx, t, st, env, dir, "manual", root)
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded (events: %s)", final.State, msgs)
	}
	if strings.Contains(msgs, "synced ") || strings.Contains(msgs, "skipped sync") {
		t.Fatalf("unexpected sync event when auto_sync=false:\n%s", msgs)
	}
}

func TestSourceAutoSyncFailureFailsClosed(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	brokenURL := "file://" + filepath.Join(t.TempDir(), "missing.git")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "broken", Kind: store.SourceGit, URI: brokenURL, Ref: "main", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ranMarker := filepath.Join(t.TempDir(), "ran")
	binDir := t.TempDir()
	script := "#!/bin/sh\necho ran > " + ranMarker + "\n"
	if err := os.WriteFile(filepath.Join(binDir, executor.AnsibleBinary), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	final, msgs := runDriverJob(ctx, t, st, env, dir, "broken", root)
	if final.State != store.StateFailed {
		t.Fatalf("ansibleJobDriver state = %s, want failed (events: %s)", final.State, msgs)
	}
	if !strings.Contains(msgs, "source sync:") {
		t.Fatalf("expected source sync failure in events:\n%s", msgs)
	}
	if strings.Contains(msgs, brokenURL) || strings.Contains(msgs, strings.TrimPrefix(brokenURL, "file://")) {
		t.Fatalf("raw git URL or path leaked into job events:\n%s", msgs)
	}
	if _, err := os.Stat(ranMarker); err == nil {
		t.Fatal("ansible-playbook ran despite sync failure")
	}

	var out, warn bytes.Buffer
	_, err := runPlaybookInline(ctx, st, dir, queue.Spec{
		Runbook: "playbook", Kind: executor.KindAnsible, Trigger: "manual",
		Argv:   executor.AnsibleArgv(filepath.Join(root, "site.yml"), ""),
		Dir:    root,
		Source: "broken",
	}, &out, &warn, nil)
	if err == nil || !strings.Contains(err.Error(), "source sync:") {
		t.Fatalf("runPlaybookInline err = %v, want source sync error", err)
	}
	if _, err := os.Stat(ranMarker); err == nil {
		t.Fatal("ansible-playbook ran inline despite sync failure")
	}
}

func TestHookJobDriverHoldsSourceReadLock(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	remoteURL, _, _ := initAutoSyncRemote(t, "main")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "infra", Kind: store.SourceGit, URI: remoteURL, Ref: "main", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.New(st, dir, nil).SyncSource(ctx, env, "infra", ""); err != nil {
		t.Fatal(err)
	}
	loc, err := source.Resolve(dir, store.SourceGit, "infra", remoteURL, false)
	if err != nil {
		t.Fatal(err)
	}

	started := filepath.Join(t.TempDir(), "started")
	release := filepath.Join(t.TempDir(), "release")
	drv := hookJobDriver{store: st, env: env, dataDir: dir}
	q := queue.New(st, drv, queue.Options{Workers: 1, PollInterval: 10 * time.Millisecond})
	job, err := q.Enqueue(ctx, queue.Spec{
		Runbook: "hook", Kind: hooks.JobKind, Trigger: "manual",
		Argv:   []string{"sh", "-c", `touch "$1"; while [ ! -f "$2" ]; do sleep 0.02; done`, "_", started, release},
		Dir:    loc.Root,
		Source: "infra",
	})
	if err != nil {
		t.Fatalf("enqueue hook: %v", err)
	}

	drainErr := make(chan error, 1)
	go func() {
		drainErr <- q.Drain(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = os.WriteFile(release, []byte("go"), 0o644)
			t.Fatal("hook did not start before deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}

	lockCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	unlock, err := source.LockSync(lockCtx, loc.Root)
	if err == nil {
		unlock()
		_ = os.WriteFile(release, []byte("go"), 0o644)
		t.Fatal("source.LockSync succeeded while hookJobDriver was running")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		_ = os.WriteFile(release, []byte("go"), 0o644)
		t.Fatalf("source.LockSync err = %v, want DeadlineExceeded", err)
	}

	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-drainErr; err != nil {
		t.Fatalf("drain hook: %v", err)
	}
	final, err := st.GetJob(ctx, job.ID)
	if err != nil || final.State != store.StateSucceeded {
		t.Fatalf("hook job = %+v (%v), want succeeded", final, err)
	}

	postUnlock, err := source.LockSync(ctx, loc.Root)
	if err != nil {
		t.Fatalf("source.LockSync after hook completion: %v", err)
	}
	postUnlock()
}

func TestBootstrapAndHandoffSyncSourceBeforeHooks(t *testing.T) {
	st, env, dir := openAutoSyncFixture(t)
	ctx := context.Background()
	remoteURL, work, _ := initAutoSyncRemote(t, "main")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "infra", Kind: store.SourceGit, URI: remoteURL, Ref: "main", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.New(st, dir, nil).SyncSource(ctx, env, "infra", ""); err != nil {
		t.Fatal(err)
	}

	// Simulate a running daemon so bootstrap and handoff proceed to compose steps.
	lock, err := acquireServeLock(dir)
	if err != nil {
		t.Fatalf("acquireServeLock: %v", err)
	}
	defer lock.release()
	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer healthSrv.Close()
	if err := api.WriteAddress(filepath.Join(dir, api.AddressFile), healthSrv.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}

	tofuDir := t.TempDir()
	if _, err := st.CreateWorkspace(ctx, store.Workspace{Name: "edge", TofuDir: tofuDir}); err != nil {
		t.Fatal(err)
	}
	pb := filepath.Join(t.TempDir(), "site.yml")
	if err := os.WriteFile(pb, []byte("---\n- hosts: all\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Push a commit adding .exocomp/hooks.yml so stale checkouts have no hooks.
	pushHook := func(cmd string) string {
		hookDir := filepath.Join(work, ".exocomp")
		if err := os.MkdirAll(hookDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hookDir, "hooks.yml"), []byte("pre_run:\n  - name: prep\n    run: \""+cmd+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runAutoSyncGit(t, work, "add", ".exocomp/hooks.yml")
		runAutoSyncGit(t, work, "commit", "-m", "hook "+cmd)
		runAutoSyncGit(t, work, "push", "origin", "main")
		return runAutoSyncGit(t, work, "rev-parse", "HEAD")
	}

	sha2 := pushHook("echo v2")
	var out, warn bytes.Buffer
	if err := runBootstrap(ctx, &out, &warn, outputText, bootstrapSpec{
		workspace: "edge", playbook: pb, sourceName: "infra",
	}); err != nil {
		t.Fatalf("runBootstrap: %v", err)
	}
	if !strings.Contains(warn.String(), "synced main @ "+short(sha2)) {
		t.Fatalf("bootstrap warn missing sync line:\n%s", warn.String())
	}
	if !strings.Contains(out.String(), "(3 step(s))") {
		t.Fatalf("bootstrap did not compose synced pre_run hook:\n%s", out.String())
	}

	sha3 := pushHook("echo v3")
	out.Reset()
	warn.Reset()
	if err := runHandoff(ctx, &out, &warn, handoffSpec{
		workspace: "edge", playbook: pb, sourceName: "infra",
	}); err != nil {
		t.Fatalf("runHandoff: %v", err)
	}
	if !strings.Contains(warn.String(), "synced main @ "+short(sha3)) {
		t.Fatalf("handoff warn missing sync line:\n%s", warn.String())
	}
	if !strings.Contains(out.String(), "(3 step(s))") {
		t.Fatalf("handoff did not compose synced pre_run hook:\n%s", out.String())
	}
}
