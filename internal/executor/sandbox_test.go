package executor_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"exocomp.dev/exocomp/internal/executor"
)

// argvOf builds the launcher invocation for one profile, failing the test if
// the guard refuses it.
func argvOf(t *testing.T, kind string, opts executor.SandboxOptions, argv []string) []string {
	t.Helper()
	full, err := executor.ProfileFor(kind, opts).Command(argv)
	if err != nil {
		t.Fatalf("build %s command: %v", kind, err)
	}
	return full
}

// flagValues returns every value that followed name in argv.
func flagValues(argv []string, name string) []string {
	var out []string
	for i := range argv {
		if argv[i] == name && i+1 < len(argv) {
			out = append(out, argv[i+1])
		}
	}
	return out
}

func TestSandboxArgvWrapsTheCommand(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	full := argvOf(t, executor.KindTofu, executor.SandboxOptions{
		Binary:       "/opt/nono",
		DataDir:      data,
		ReadPaths:    []string{filepath.Join(data, "cache", "collections")},
		WritePaths:   []string{filepath.Join(data, "run")},
		ConnectPorts: []int{41235},
	}, []string{"/usr/bin/tofu", "plan", "-no-color"})

	if got, want := full[:4], []string{"/opt/nono", "run", "--silent", "--no-audit"}; !slices.Equal(got, want) {
		t.Errorf("launcher prefix = %v, want %v", got, want)
	}
	profiles := flagValues(full, "--profile")
	if len(profiles) != 1 {
		t.Fatalf("--profile = %v, want one profile path", profiles)
	}
	body, err := os.ReadFile(profiles[0])
	if err != nil {
		t.Fatalf("read profile %s: %v", profiles[0], err)
	}
	if !strings.Contains(string(body), `"af_unix_mediation":"pathname"`) {
		t.Errorf("profile %s does not enable pathname AF_UNIX mediation: %s", profiles[0], body)
	}
	if !slices.Contains(full, "--block-net") {
		t.Errorf("profile does not pass --block-net: %v", full)
	}

	sep := slices.Index(full, "--")
	if sep < 0 {
		t.Fatalf("argv has no -- separator: %v", full)
	}
	if got, want := full[sep+1:], []string{"/usr/bin/tofu", "plan", "-no-color"}; !slices.Equal(got, want) {
		t.Errorf("wrapped argv = %v, want %v", got, want)
	}

	if got, want := flagValues(full, "--read"), []string{filepath.Join(data, "cache", "collections")}; !slices.Equal(got, want) {
		t.Errorf("--read = %v, want %v", got, want)
	}
	if got, want := flagValues(full, "--allow"), []string{filepath.Join(data, "run")}; !slices.Equal(got, want) {
		t.Errorf("--allow = %v, want %v", got, want)
	}
	if got, want := flagValues(full, "--allow-connect-port"), []string{"443", "41235"}; !slices.Equal(got, want) {
		t.Errorf("--allow-connect-port = %v, want %v", got, want)
	}
}

// TestSandboxEgressIsPerKind: Landlock filters TCP by port and not by
// destination, so the port list is the whole network policy a kind gets.
func TestSandboxEgressIsPerKind(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	for _, tc := range []struct {
		kind string
		want []string
	}{
		{executor.KindAnsible, []string{"22"}},
		{executor.KindTofu, []string{"443"}},
		{"shell", nil},
		{"backup", nil},
	} {
		full := argvOf(t, tc.kind, executor.SandboxOptions{DataDir: data}, []string{"/bin/true"})
		if !slices.Contains(full, "--block-net") {
			t.Errorf("%s: profile does not block outbound network: %v", tc.kind, full)
		}
		if got := flagValues(full, "--allow-connect-port"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: egress ports = %v, want %v", tc.kind, got, tc.want)
		}
	}
}

// TestSandboxProxyModeReplacesBlockNet: nono refuses --block-net next to
// --allow-domain, so a profile that names domains drops it and reaches the
// network only through the proxy, which also resolves names for the child.
func TestSandboxProxyModeReplacesBlockNet(t *testing.T) {
	t.Parallel()

	full := argvOf(t, "deps", executor.SandboxOptions{
		DataDir: t.TempDir(), AllowDomains: []string{"pypi.org", "files.pythonhosted.org", "pypi.org"},
	}, []string{"/bin/true"})

	if slices.Contains(full, "--block-net") {
		t.Errorf("proxy mode still passes --block-net: %v", full)
	}
	if got, want := flagValues(full, "--allow-domain"), []string{"files.pythonhosted.org", "pypi.org"}; !slices.Equal(got, want) {
		t.Errorf("--allow-domain = %v, want %v", got, want)
	}
	if got := flagValues(full, "--allow-connect-port"); len(got) != 0 {
		t.Errorf("proxy mode carries raw connect ports %v", got)
	}
}

// TestSandboxRefusesMixedEgressModes: ports and domains are separate egress
// modes, a blank domain is not a domain, and a wildcard would let a name that
// resolves to loopback or the LAN through the proxy. Each is refused rather than
// handed to nono to interpret.
func TestSandboxRefusesMixedEgressModes(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	for _, tc := range []struct {
		name string
		kind string
		opts executor.SandboxOptions
	}{
		{"ports and domains", "deps", executor.SandboxOptions{DataDir: data, ConnectPorts: []int{443}, AllowDomains: []string{"pypi.org"}}},
		{"a kind that adds its own port", executor.KindAnsible, executor.SandboxOptions{DataDir: data, AllowDomains: []string{"pypi.org"}}},
		{"a blank domain", "deps", executor.SandboxOptions{DataDir: data, AllowDomains: []string{" "}}},
		{"a wildcard", "deps", executor.SandboxOptions{DataDir: data, AllowDomains: []string{"*"}}},
		{"a wildcard subdomain", "deps", executor.SandboxOptions{DataDir: data, AllowDomains: []string{"*.example.com"}}},
	} {
		if _, err := executor.ProfileFor(tc.kind, tc.opts).Command([]string{"/bin/true"}); err == nil {
			t.Errorf("%s: the profile was accepted", tc.name)
		}
	}
}

// TestValidateDomain: only lowercase DNS names pass. The proxy relays to whatever
// a name resolves to, so anything that is an address or loopback by name, and any
// pattern, is refused before it reaches nono.
func TestValidateDomain(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"pypi.org", "files.pythonhosted.org", "index.example.net", "my-index.lan", "xn--bcher-kva.example", "a.b-c.d1"} {
		if err := executor.ValidateDomain(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", " ", "*", "*.example.com", "PyPI.org", "pypi.org.", " pypi.org", "pypi.org:443", "https://pypi.org",
		"pypi.org/simple", "-bad.org", "bad-.org", "a..b", "über.example",
		"localhost", "foo.localhost",
		"127.0.0.1", "10.1.2.3", "169.254.169.254", "0.0.0.0", "127.1", "2130706433", "0x7f000001", "1.0x7f", "::1",
		strings.Repeat("a", 64) + ".org", strings.Repeat("a.", 130) + "org",
	} {
		if err := executor.ValidateDomain(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestSandboxNeverGrantsAUnixSocket: no profile grants any unix socket unless
// the caller explicitly names one, and even then the guard refuses any socket
// grant covering the data dir, a protected file, or a relative path.
func TestSandboxNeverGrantsAUnixSocket(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	for _, kind := range []string{executor.KindAnsible, executor.KindTofu, "shell", "probe"} {
		full := argvOf(t, kind, executor.SandboxOptions{
			DataDir:    data,
			ReadPaths:  []string{filepath.Join(data, "cache")},
			WritePaths: []string{filepath.Join(data, "run")},
		}, []string{"/bin/true"})

		for _, arg := range full {
			if strings.HasPrefix(arg, "--allow-unix-socket") {
				t.Errorf("%s: profile grants a unix socket: %v", kind, full)
			}
		}
	}

	okDir := filepath.Join(data, "run", "job-1", "t")
	okSock := "/run/systemd/resolve/io.systemd.Resolve"
	full := argvOf(t, executor.KindAnsible, executor.SandboxOptions{
		DataDir:                data,
		UnixSockets:            []string{okSock},
		UnixSocketSubtrees:     []string{okDir},
		UnixSocketDirBinds:     []string{okDir},
		UnixSocketSubtreeBinds: []string{okDir},
	}, []string{"/bin/true"})
	if got := flagValues(full, "--allow-unix-socket"); !slices.Equal(got, []string{okSock}) {
		t.Errorf("--allow-unix-socket = %v, want [%s]", got, okSock)
	}
	if got := flagValues(full, "--allow-unix-socket-subtree"); !slices.Equal(got, []string{okDir}) {
		t.Errorf("--allow-unix-socket-subtree = %v, want [%s]", got, okDir)
	}
	if got := flagValues(full, "--allow-unix-socket-dir-bind"); !slices.Equal(got, []string{okDir}) {
		t.Errorf("--allow-unix-socket-dir-bind = %v, want [%s]", got, okDir)
	}
	if got := flagValues(full, "--allow-unix-socket-subtree-bind"); !slices.Equal(got, []string{okDir}) {
		t.Errorf("--allow-unix-socket-subtree-bind = %v, want [%s]", got, okDir)
	}

	for _, bad := range []string{data, filepath.Dir(data), filepath.Join(data, "host.key"), "rel.sock"} {
		for _, tc := range []struct {
			name string
			opts executor.SandboxOptions
		}{
			{"UnixSockets", executor.SandboxOptions{DataDir: data, UnixSockets: []string{bad}}},
			{"UnixSocketSubtrees", executor.SandboxOptions{DataDir: data, UnixSocketSubtrees: []string{bad}}},
			{"UnixSocketDirBinds", executor.SandboxOptions{DataDir: data, UnixSocketDirBinds: []string{bad}}},
			{"UnixSocketSubtreeBinds", executor.SandboxOptions{DataDir: data, UnixSocketSubtreeBinds: []string{bad}}},
		} {
			if _, err := executor.ProfileFor("shell", tc.opts).Command([]string{"/bin/true"}); err == nil {
				t.Errorf("%s(%q): accepted, want refused", tc.name, bad)
			}
		}
	}
}

// TestSandboxGuardRefusesGrantsOverTheDataDir is the central guard. A grant
// covering the data dir, one of its protected files, or the filesystem root
// hands a playbook the database and the keys, which is the one thing this tier
// exists to prevent.
func TestSandboxGuardRefusesGrantsOverTheDataDir(t *testing.T) {
	t.Parallel()

	data := "/srv/exocomp"
	for _, tc := range []struct {
		name    string
		grant   string
		refused bool
	}{
		{"the data dir itself", data, true},
		{"an ancestor of the data dir", "/srv", true},
		{"the filesystem root", "/", true},
		{"the database", filepath.Join(data, "exocomp.db"), true},
		{"the write-ahead log", filepath.Join(data, "exocomp.db-wal"), true},
		{"the host key", filepath.Join(data, "host.key"), true},
		{"the keyring", filepath.Join(data, "keyring.age"), true},
		{"the daemon lock", filepath.Join(data, "serve.lock"), true},
		{"the recorded backend address", filepath.Join(data, "state-backend.addr"), true},
		{"a relative path", "run", true},
		{"the private run dir", filepath.Join(data, "run"), false},
		{"the provider cache", filepath.Join(data, "tofu", "plugin-cache"), false},
		{"the vendored collections", filepath.Join(data, "cache", "collections"), false},
		{"an unrelated tree", "/opt/tools", false},
	} {
		for _, mode := range []string{"read", "write"} {
			opts := executor.SandboxOptions{DataDir: data}
			if mode == "read" {
				opts.ReadPaths = []string{tc.grant}
			} else {
				opts.WritePaths = []string{tc.grant}
			}

			_, err := executor.ProfileFor("shell", opts).Command([]string{"/bin/true"})
			switch {
			case tc.refused && err == nil:
				t.Errorf("%s (%s): accepted, want refused", tc.name, mode)
			case !tc.refused && err != nil:
				t.Errorf("%s (%s): refused (%v), want accepted", tc.name, mode, err)
			}
		}
	}
}

// TestSandboxGuardFailsClosedWithoutADataDir: a profile that does not know
// what to protect cannot protect it, and building one anyway would be a
// sandbox that looks enforced and is not.
func TestSandboxGuardFailsClosedWithoutADataDir(t *testing.T) {
	t.Parallel()

	if _, err := executor.ProfileFor("shell", executor.SandboxOptions{}).Command([]string{"/bin/true"}); err == nil {
		t.Fatal("a profile with no data dir was accepted")
	}
}

// TestSandboxGrantsTheWorkingDirectory: nono refuses a working directory it
// holds no grant on, and a run's own directory is one it always needs.
func TestSandboxGrantsTheWorkingDirectory(t *testing.T) {
	t.Parallel()

	data, work := t.TempDir(), t.TempDir()
	var got []string
	inner := driverFunc(func(_ context.Context, spec executor.Spec, _ executor.EventSink) (executor.Result, error) {
		got = spec.Argv
		return executor.Result{}, nil
	})

	sb := executor.NewSandbox("shell", executor.SandboxOptions{DataDir: data}, inner)
	if _, err := sb.Run(context.Background(),
		executor.Spec{Argv: []string{"/bin/true"}, Dir: work}, executor.SinkFunc(func(executor.Event) {}),
	); err != nil {
		t.Fatalf("run: %v", err)
	}

	if !slices.Contains(flagValues(got, "--allow"), work) {
		t.Errorf("working directory %s is not granted: %v", work, got)
	}
}

// TestSandboxRefusesAWorkingDirectoryOverTheDataDir: the working directory is a
// grant like any other, so it goes through the same guard.
func TestSandboxRefusesAWorkingDirectoryOverTheDataDir(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	sb := executor.NewSandbox("shell", executor.SandboxOptions{DataDir: data}, nil)
	_, err := sb.Run(context.Background(),
		executor.Spec{Argv: []string{"/bin/true"}, Dir: data}, executor.SinkFunc(func(executor.Event) {}))
	if err == nil {
		t.Fatal("a run whose working directory is the data dir was accepted")
	}
}

// driverFunc adapts a function to executor.Driver.
type driverFunc func(context.Context, executor.Spec, executor.EventSink) (executor.Result, error)

// Run implements executor.Driver.
func (f driverFunc) Run(ctx context.Context, spec executor.Spec, sink executor.EventSink) (
	executor.Result, error) {
	return f(ctx, spec, sink)
}

// TestSandboxReadFileGrantsAreDistinct: a single-file read grant emits
// --read-file, so /etc/passwd (which ssh resolves the local user through) is
// reachable without widening a whole directory into the sandbox.
func TestSandboxReadFileGrantsAreDistinct(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	full := argvOf(t, executor.KindAnsible, executor.SandboxOptions{
		DataDir:   data,
		ReadFiles: []string{"/etc/passwd"},
	}, []string{"/usr/bin/ansible-playbook", "play.yml"})

	if got := flagValues(full, "--read-file"); !slices.Contains(got, "/etc/passwd") {
		t.Errorf("--read-file = %v, want it to grant /etc/passwd", got)
	}
	if slices.Contains(flagValues(full, "--read"), "/etc/passwd") {
		t.Errorf("a single-file grant widened into a --read directory grant")
	}
}

// TestSandboxGuardRefusesAReadFileOverAKey: a --read-file grant is validated
// against the denied set too, so it cannot be pointed at the keyring or host key.
func TestSandboxGuardRefusesAReadFileOverAKey(t *testing.T) {
	t.Parallel()

	data := t.TempDir()
	_, err := executor.ProfileFor("shell", executor.SandboxOptions{
		DataDir:   data,
		ReadFiles: []string{filepath.Join(data, "keyring.age")},
	}).Command([]string{"/bin/true"})
	if err == nil {
		t.Fatal("a read-file grant on the keyring was accepted")
	}
}

// TestSandboxGuardNamesTheFixForASourceAncestor: the refusal an operator hits
// when a playbook sits above the data dir must point at the fix, not just the
// symptom.
func TestSandboxGuardNamesTheFixForASourceAncestor(t *testing.T) {
	t.Parallel()

	data := "/srv/exocomp/data/exocomp"
	_, err := executor.ProfileFor(executor.KindAnsible, executor.SandboxOptions{
		DataDir:   data,
		ReadPaths: []string{"/srv/exocomp"},
	}).Command([]string{"/usr/bin/ansible-playbook", "play.yml"})
	if err == nil {
		t.Fatal("a grant above the data dir was accepted")
	}
	if !strings.Contains(err.Error(), "may not be an ancestor of the data dir") {
		t.Errorf("refusal does not name the fix: %v", err)
	}
}

// TestSandboxGuardResolvesSymlinkedAncestor: the guard compares symlink-resolved
// paths, so a grant that reaches the data dir only through a symlinked ancestor
// is still refused. A lexical compare would let it through.
func TestSandboxGuardResolvesSymlinkedAncestor(t *testing.T) {
	t.Parallel()

	realRoot := t.TempDir()
	dataDir := filepath.Join(realRoot, "exocomp")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	// A symlink standing in for a grant that points at the data dir's parent.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realRoot, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	_, err := executor.ProfileFor("shell", executor.SandboxOptions{
		DataDir:   dataDir,
		ReadPaths: []string{link},
	}).Command([]string{"/bin/true"})
	if err == nil {
		t.Fatal("a grant reaching the data dir through a symlink was accepted")
	}
}
