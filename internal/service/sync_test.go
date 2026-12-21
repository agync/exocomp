package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/store"
)

func cleanGitEnv() []string {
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

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initTestBareRepo(t *testing.T, branch string) (remoteURL, sha string) {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	work := filepath.Join(t.TempDir(), "work")
	runGitTest(t, filepath.Dir(bare), "init", "--bare", "-b", branch, bare)
	runGitTest(t, filepath.Dir(work), "init", "-b", branch, work)
	if err := os.WriteFile(filepath.Join(work, "site.yml"), []byte("---\n- hosts: all\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, work, "add", "site.yml")
	runGitTest(t, work, "commit", "-m", "init")
	runGitTest(t, work, "remote", "add", "origin", "file://"+bare)
	runGitTest(t, work, "push", "-u", "origin", branch)
	sha = runGitTest(t, work, "rev-parse", "HEAD")
	return "file://" + bare, sha
}

type fakeOpener struct {
	called bool
	pt     []byte
}

func (f *fakeOpener) OpenSecret(secrets.SealedSecret) ([]byte, error) {
	f.called = true
	cp := make([]byte, len(f.pt))
	copy(cp, f.pt)
	return cp, nil
}

func openTestServiceStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dir
}

func TestSyncSourceGitAndPathRefusal(t *testing.T) {
	st, dir := openTestServiceStore(t)
	ctx := context.Background()
	remoteURL, sha := initTestBareRepo(t, "trunk")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "infra", Kind: store.SourceGit, URI: remoteURL, Ref: "", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSource(ctx, store.Source{
		Name: "local", Kind: store.SourcePath, URI: dir, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	svc := New(st, dir, nil)
	res, err := svc.SyncSource(ctx, nil, "infra", "")
	if err != nil {
		t.Fatalf("SyncSource(infra): %v", err)
	}
	if res.Ref != "" || res.ResolvedRef != "trunk" || res.SHA != sha || res.Skipped {
		t.Fatalf("unexpected sync result: %+v (want Ref=\"\" ResolvedRef=trunk SHA=%s Skipped=false)", res, sha)
	}

	got, err := st.SourceByName(ctx, "infra")
	if err != nil {
		t.Fatal(err)
	}
	if got.Ref != "" || got.LastSyncSHA != sha {
		t.Fatalf("recorded source = (ref=%q, sha=%q), want (\"\", %q)", got.Ref, got.LastSyncSHA, sha)
	}

	if _, err := svc.SyncSource(ctx, nil, "local", ""); err == nil || !strings.Contains(err.Error(), "only git sources sync") {
		t.Fatalf("SyncSource(local) err = %v, want path refusal", err)
	}
}

func TestSyncSourceWrapsGitErrAndUsesOpener(t *testing.T) {
	st, dir := openTestServiceStore(t)
	ctx := context.Background()

	if _, err := st.CreateSecret(ctx, store.SecretRow{
		Name: "source/priv/deploy-key", Kind: "deploy-key",
		Nonce: []byte("123456789012"), Ciphertext: []byte("ct"), AAD: "source/priv/deploy-key|deploy-key",
		Source: store.SecretSourceUser,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSource(ctx, store.Source{
		Name: "priv", Kind: store.SourceGit, URI: "file:///nonexistent/repo.git",
		Ref: "main", DeployKeySecret: "source/priv/deploy-key", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	opener := &fakeOpener{pt: []byte("not-a-real-key")}
	_, err := New(st, dir, nil).SyncSource(ctx, opener, "priv", "")
	if !opener.called {
		t.Fatal("expected opener.OpenSecret to be called for deploy key")
	}
	if !errors.Is(err, ErrGitSync) {
		t.Fatalf("err = %v, want ErrGitSync", err)
	}
}

func TestSyncSourceForRun(t *testing.T) {
	st, dir := openTestServiceStore(t)
	ctx := context.Background()
	remoteURL, sha := initTestBareRepo(t, "main")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "auto-on", Kind: store.SourceGit, URI: remoteURL, Ref: "main", AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSource(ctx, store.Source{
		Name: "auto-off", Kind: store.SourceGit, URI: "file:///nonexistent/off.git", Ref: "main", AutoSync: false, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSource(ctx, store.Source{
		Name: "local", Kind: store.SourcePath, URI: dir, AutoSync: false, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	svc := New(st, dir, nil)
	for _, name := range []string{"", "missing", "local", "auto-off"} {
		_, synced, err := svc.SyncSourceForRun(ctx, nil, name)
		if err != nil || synced {
			t.Fatalf("SyncSourceForRun(%q) = (synced=%v, err=%v), want (false, nil)", name, synced, err)
		}
	}

	res, synced, err := svc.SyncSourceForRun(ctx, nil, "auto-on")
	if err != nil || !synced || res.SHA != sha {
		t.Fatalf("SyncSourceForRun(auto-on) = (%+v, synced=%v, err=%v), want synced=true sha=%s", res, synced, err, sha)
	}
}

func TestSyncSourceSkipsLockedCommitWithoutTouchingDB(t *testing.T) {
	st, dir := openTestServiceStore(t)
	ctx := context.Background()
	remoteURL, sha := initTestBareRepo(t, "main")

	if _, err := st.CreateSource(ctx, store.Source{
		Name: "pinned", Kind: store.SourceGit, URI: remoteURL, Ref: sha, AutoSync: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	svc := New(st, dir, nil)
	if _, err := svc.SyncSource(ctx, nil, "pinned", ""); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	// Remove the bare remote so any network/fetch attempt on the second sync fails.
	if err := os.RemoveAll(strings.TrimPrefix(remoteURL, "file://")); err != nil {
		t.Fatal(err)
	}
	res, err := svc.SyncSource(ctx, nil, "pinned", "")
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if !res.Skipped || res.SHA != sha {
		t.Fatalf("second sync = %+v, want Skipped=true SHA=%s", res, sha)
	}
	got, err := st.SourceByName(ctx, "pinned")
	if err != nil {
		t.Fatalf("SourceByName: %v", err)
	}
	if got.LastSyncSHA != sha || got.Ref != sha {
		t.Fatalf("stored source changed after skipped sync: %+v", got)
	}
}
