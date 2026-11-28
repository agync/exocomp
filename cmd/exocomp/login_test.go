package main

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"exocomp.dev/exocomp/internal/client"
)

// withConfigHome points XDG_CONFIG_HOME at a temp dir so a test's login writes
// an isolated hosts.toml, never the operator's real one.
func withConfigHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, "exocomp", hostsFileName)
}

// loginTLSServer returns an httptest TLS server and its cert fingerprint.
func loginTLSServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	return srv, client.Fingerprint(srv.Certificate().Raw)
}

func runLoginCmd(t *testing.T, args []string, stdin string) (string, string, error) {
	t.Helper()
	root := newRootCmd()
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errb.String(), err
}

func TestLoginPinsAndStores0600(t *testing.T) {
	path := withConfigHome(t)
	srv, fp := loginTLSServer(t)

	out, _, err := runLoginCmd(t,
		[]string{"login", srv.URL, "--name", "box", "--token", "exo_secret", "--assume-yes"}, "")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if !strings.Contains(out, fp) {
		t.Errorf("login did not print the fingerprint:\n%s", out)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("hosts.toml not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != fs.FileMode(0o600) {
		t.Errorf("hosts.toml perms = %o, want 600", perm)
	}

	cfg, err := loadHostsConfig()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := cfg.Hosts["box"]
	if !ok {
		t.Fatalf("no stored entry: %+v", cfg)
	}
	if entry.Token != "exo_secret" || !sameFP(entry.Fingerprint, fp) {
		t.Errorf("stored entry wrong: %+v", entry)
	}
	if cfg.Default != "box" {
		t.Errorf("first login should adopt default, got %q", cfg.Default)
	}
}

func TestLoginTokenFromEnv(t *testing.T) {
	withConfigHome(t)
	srv, _ := loginTLSServer(t)
	t.Setenv(tokenEnv, "exo_from_env")

	if _, _, err := runLoginCmd(t, []string{"login", srv.URL, "--name", "box", "--assume-yes"}, ""); err != nil {
		t.Fatalf("login: %v", err)
	}
	cfg, _ := loadHostsConfig()
	if cfg.Hosts["box"].Token != "exo_from_env" {
		t.Errorf("token not taken from env: %+v", cfg.Hosts["box"])
	}
}

func TestLoginRequiresToken(t *testing.T) {
	withConfigHome(t)
	srv, _ := loginTLSServer(t)
	_, _, err := runLoginCmd(t, []string{"login", srv.URL, "--name", "box", "--assume-yes"}, "")
	if err == nil || !strings.Contains(err.Error(), "no token") {
		t.Fatalf("want no-token error, got %v", err)
	}
}

func TestLoginChangedFingerprintWarns(t *testing.T) {
	withConfigHome(t)
	srv, realFP := loginTLSServer(t)

	// Pre-seed the alias with a DIFFERENT (stale) fingerprint, standing in for a
	// previously-pinned cert. (httptest reuses one baked-in cert across servers,
	// so a second server cannot produce a genuinely different fingerprint — the
	// stale pin is injected directly instead.)
	staleFP := "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF"
	if sameFP(staleFP, realFP) {
		t.Fatal("baked-in cert unexpectedly matched the stale fingerprint")
	}
	seed := hostsConfig{Hosts: map[string]hostEntry{
		"box": {Endpoint: srv.URL, Fingerprint: staleFP, Token: "t"},
	}}
	if err := saveHostsConfig(seed); err != nil {
		t.Fatal(err)
	}

	// Re-login: the presented cert differs from the pin, so without --replace-pin
	// it must warn loudly and refuse.
	_, errOut, err := runLoginCmd(t,
		[]string{"login", srv.URL, "--name", "box", "--token", "t"}, "y\n")
	if err == nil {
		t.Fatal("changed fingerprint must refuse without --replace-pin")
	}
	if !strings.Contains(errOut, "CHANGED") {
		t.Errorf("expected a loud CHANGED warning, got:\n%s", errOut)
	}

	// The stored pin must be UNCHANGED after the refusal (fail-closed).
	cfg, _ := loadHostsConfig()
	if !sameFP(cfg.Hosts["box"].Fingerprint, staleFP) {
		t.Errorf("refused login must not overwrite the pin: %+v", cfg.Hosts["box"])
	}

	// With --replace-pin the re-key is accepted and the pin advances to the real one.
	if _, _, err := runLoginCmd(t,
		[]string{"login", srv.URL, "--name", "box", "--token", "t", "--replace-pin"}, ""); err != nil {
		t.Fatalf("confirmed re-key: %v", err)
	}
	cfg, _ = loadHostsConfig()
	if !sameFP(cfg.Hosts["box"].Fingerprint, realFP) {
		t.Errorf("confirmed re-key should advance the pin: %+v", cfg.Hosts["box"])
	}
}

func TestLoginRefusedOnDecline(t *testing.T) {
	withConfigHome(t)
	srv, _ := loginTLSServer(t)
	// Interactive-looking stdin with a "no" answer; but SetIn is not a TTY, so
	// confirmPin refuses on non-interactive stdin regardless — either way nothing
	// is stored.
	_, _, err := runLoginCmd(t, []string{"login", srv.URL, "--name", "box", "--token", "t"}, "n\n")
	if err == nil {
		t.Fatal("expected refusal without --assume-yes on non-interactive stdin")
	}
	cfg, _ := loadHostsConfig()
	if _, ok := cfg.Hosts["box"]; ok {
		t.Error("declined login must store nothing")
	}
}

func TestDefaultAlias(t *testing.T) {
	cases := map[string]string{
		"hub.tailnet.ts.net:8443":         "hub",
		"https://hub.tailnet.ts.net:8443": "hub",
		"box":                             "box",
		"10.0.0.5:8443":                   "10",
	}
	for in, want := range cases {
		got, err := defaultAlias(in)
		if err != nil {
			t.Errorf("defaultAlias(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("defaultAlias(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestLoginAssumeYesCannotReplaceAPin proves --assume-yes cannot replace an
// existing pin: it is a
// root persistent flag every script and agent harness must pass to pin at all on
// non-interactive stdin, so it must NOT double as consent to overwrite a CHANGED
// fingerprint. A machine-in-the-middle answering the endpoint gets a refusal and
// an untouched hosts.toml; replacing a pin takes the separate --replace-pin.
func TestLoginAssumeYesCannotReplaceAPin(t *testing.T) {
	withConfigHome(t)
	srv, realFP := loginTLSServer(t)

	staleFP := "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF"
	seed := hostsConfig{Hosts: map[string]hostEntry{
		"box": {Endpoint: srv.URL, Fingerprint: staleFP, Token: "old-token"},
	}}
	if err := saveHostsConfig(seed); err != nil {
		t.Fatal(err)
	}

	_, errOut, err := runLoginCmd(t,
		[]string{"login", srv.URL, "--name", "box", "--token", "new-token", "--assume-yes"}, "")
	if err == nil {
		t.Fatal("--assume-yes must not overwrite a changed fingerprint")
	}
	if !strings.Contains(errOut, "CHANGED") {
		t.Errorf("expected a loud CHANGED warning, got:\n%s", errOut)
	}
	cfg, _ := loadHostsConfig()
	if !sameFP(cfg.Hosts["box"].Fingerprint, staleFP) || cfg.Hosts["box"].Token != "old-token" {
		t.Fatalf("refused login rewrote the entry: %+v", cfg.Hosts["box"])
	}

	// The deliberate, login-only consent replaces it.
	if _, _, err := runLoginCmd(t,
		[]string{"login", srv.URL, "--name", "box", "--token", "new-token", "--replace-pin"}, ""); err != nil {
		t.Fatalf("--replace-pin re-key: %v", err)
	}
	cfg, _ = loadHostsConfig()
	if !sameFP(cfg.Hosts["box"].Fingerprint, realFP) || cfg.Hosts["box"].Token != "new-token" {
		t.Errorf("--replace-pin should advance the pin: %+v", cfg.Hosts["box"])
	}
}

// TestLoginRefusesAliasEndpointChange: an alias already pinned to one endpoint
// is not silently re-pointed at another host by a login that reuses its name
// — the same deliberate consent required to replace a changed fingerprint pin
// is required here too.
func TestLoginRefusesAliasEndpointChange(t *testing.T) {
	withConfigHome(t)
	srv, fp := loginTLSServer(t)

	seed := hostsConfig{Hosts: map[string]hostEntry{
		"box": {Endpoint: "https://elsewhere.example:8443", Fingerprint: fp, Token: "old-token"},
	}}
	if err := saveHostsConfig(seed); err != nil {
		t.Fatal(err)
	}

	_, _, err := runLoginCmd(t,
		[]string{"login", srv.URL, "--name", "box", "--token", "new-token", "--assume-yes"}, "")
	if err == nil {
		t.Fatal("reusing an alias for a different endpoint must refuse")
	}
	cfg, _ := loadHostsConfig()
	if cfg.Hosts["box"].Endpoint != "https://elsewhere.example:8443" {
		t.Errorf("refused login rewrote the endpoint: %+v", cfg.Hosts["box"])
	}
}

func TestLoginStoresTokenAndApproveToken(t *testing.T) {
	path := withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv, fp := loginTLSServer(t)

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box",
		"--token", "exo_op", "--approve-token", "exo_ap", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("login with both tokens: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("hosts.toml not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != fs.FileMode(0o600) {
		t.Errorf("hosts.toml perms = %o, want 600", perm)
	}
	cfg, err := loadHostsConfig()
	if err != nil {
		t.Fatal(err)
	}
	entry := cfg.Hosts["box"]
	if entry.Token != "exo_op" || entry.ApproveToken != "exo_ap" || !sameFP(entry.Fingerprint, fp) {
		t.Errorf("stored entry = %+v, want token exo_op + approve_token exo_ap + fp %s", entry, fp)
	}

	// Solo login without --approve-token writes no approve_token key.
	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "solo", "--token", "exo_solo", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("solo login: %v", err)
	}
	cfg, _ = loadHostsConfig()
	if cfg.Hosts["solo"].ApproveToken != "" {
		t.Errorf("solo entry unexpectedly has approve_token: %+v", cfg.Hosts["solo"])
	}
}

func TestLoginApproveTokenFromEnv(t *testing.T) {
	withConfigHome(t)
	srv, _ := loginTLSServer(t)
	t.Setenv(tokenEnv, "exo_op_env")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "exo_ap_env")

	if _, _, err := runLoginCmd(t, []string{"login", srv.URL, "--name", "box", "--assume-yes"}, ""); err != nil {
		t.Fatalf("login from env: %v", err)
	}
	cfg, _ := loadHostsConfig()
	entry := cfg.Hosts["box"]
	if entry.Token != "exo_op_env" || entry.ApproveToken != "exo_ap_env" {
		t.Errorf("entry = %+v, want env tokens", entry)
	}
}

func TestLoginUpdateApproveTokenOnlyPreservesOperatorToken(t *testing.T) {
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv, _ := loginTLSServer(t)

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--token", "exo_op_1", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("initial login: %v", err)
	}

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--approve-token", "exo_ap_1", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("approve-token-only update: %v", err)
	}
	cfg, _ := loadHostsConfig()
	if cfg.Hosts["box"].Token != "exo_op_1" || cfg.Hosts["box"].ApproveToken != "exo_ap_1" {
		t.Fatalf("after flag update: %+v", cfg.Hosts["box"])
	}

	t.Setenv("EXOCOMP_APPROVE_TOKEN", "exo_ap_2")
	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("approve-token-only env update: %v", err)
	}
	cfg, _ = loadHostsConfig()
	if cfg.Hosts["box"].Token != "exo_op_1" || cfg.Hosts["box"].ApproveToken != "exo_ap_2" {
		t.Fatalf("after env update: %+v", cfg.Hosts["box"])
	}
}

func TestLoginUpdateOperatorTokenPreservesApproveToken(t *testing.T) {
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv, _ := loginTLSServer(t)

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--token", "exo_op_1", "--approve-token", "exo_ap_1", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("initial login: %v", err)
	}

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--token", "exo_op_2", "--assume-yes",
	}, ""); err != nil {
		t.Fatalf("operator-token-only update: %v", err)
	}
	cfg, _ := loadHostsConfig()
	if cfg.Hosts["box"].Token != "exo_op_2" || cfg.Hosts["box"].ApproveToken != "exo_ap_1" {
		t.Fatalf("entry = %+v, want token exo_op_2 and preserved approve_token exo_ap_1", cfg.Hosts["box"])
	}
}

func TestLoginApproveTokenOnlyPreservesMITMGuards(t *testing.T) {
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv, realFP := loginTLSServer(t)

	staleFP := "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF"
	if err := saveHostsConfig(hostsConfig{Hosts: map[string]hostEntry{
		"box": {Endpoint: srv.URL, Fingerprint: staleFP, Token: "exo_op_1", ApproveToken: "exo_ap_1"},
	}}); err != nil {
		t.Fatal(err)
	}

	_, errOut, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--approve-token", "exo_ap_new", "--assume-yes",
	}, "")
	if err == nil {
		t.Fatal("changed fingerprint must refuse approve-token update without --replace-pin")
	}
	if !strings.Contains(errOut, "CHANGED") {
		t.Errorf("expected CHANGED warning, got:\n%s", errOut)
	}
	cfg, _ := loadHostsConfig()
	if !sameFP(cfg.Hosts["box"].Fingerprint, staleFP) || cfg.Hosts["box"].Token != "exo_op_1" || cfg.Hosts["box"].ApproveToken != "exo_ap_1" {
		t.Fatalf("refused login modified entry: %+v", cfg.Hosts["box"])
	}

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--approve-token", "exo_ap_new", "--replace-pin",
	}, ""); err != nil {
		t.Fatalf("--replace-pin approve-token update: %v", err)
	}
	cfg, _ = loadHostsConfig()
	if !sameFP(cfg.Hosts["box"].Fingerprint, realFP) || cfg.Hosts["box"].Token != "exo_op_1" || cfg.Hosts["box"].ApproveToken != "exo_ap_new" {
		t.Errorf("after --replace-pin: %+v", cfg.Hosts["box"])
	}

	// Changing endpoint on an existing alias with --approve-token alone also refuses.
	if err := saveHostsConfig(hostsConfig{Hosts: map[string]hostEntry{
		"box": {Endpoint: "https://elsewhere.example:8443", Fingerprint: realFP, Token: "exo_op_1", ApproveToken: "exo_ap_1"},
	}}); err != nil {
		t.Fatal(err)
	}
	_, _, err = runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--approve-token", "exo_ap_new", "--assume-yes",
	}, "")
	if err == nil {
		t.Fatal("changed endpoint must refuse approve-token update without --replace-pin")
	}
	cfg, _ = loadHostsConfig()
	if cfg.Hosts["box"].Endpoint != "https://elsewhere.example:8443" || !sameFP(cfg.Hosts["box"].Fingerprint, realFP) || cfg.Hosts["box"].Token != "exo_op_1" || cfg.Hosts["box"].ApproveToken != "exo_ap_1" {
		t.Errorf("refused endpoint change rewrote entry: %+v", cfg.Hosts["box"])
	}

	// Re-pointing to another endpoint with --replace-pin must drop prior host credentials.
	_, _, err = runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--approve-token", "exo_ap_new", "--replace-pin",
	}, "")
	if err == nil || !strings.Contains(err.Error(), "no token") {
		t.Fatalf("re-pointing endpoint without --token should fail with no token, got %v", err)
	}
	cfg, _ = loadHostsConfig()
	if cfg.Hosts["box"].Endpoint != "https://elsewhere.example:8443" || cfg.Hosts["box"].Token != "exo_op_1" || cfg.Hosts["box"].ApproveToken != "exo_ap_1" {
		t.Errorf("failed re-point modified entry: %+v", cfg.Hosts["box"])
	}

	if _, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--token", "exo_op_new", "--replace-pin",
	}, ""); err != nil {
		t.Fatalf("re-point with --token and --replace-pin: %v", err)
	}
	cfg, _ = loadHostsConfig()
	if cfg.Hosts["box"].Endpoint != srv.URL || cfg.Hosts["box"].Token != "exo_op_new" || cfg.Hosts["box"].ApproveToken != "" {
		t.Errorf("re-pointed entry retained prior host credentials: %+v", cfg.Hosts["box"])
	}
}

func TestLoginFreshApproveTokenAloneRequiresPrimaryToken(t *testing.T) {
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv, _ := loginTLSServer(t)

	_, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "fresh", "--approve-token", "exo_ap", "--assume-yes",
	}, "")
	if err == nil || !strings.Contains(err.Error(), "no token") {
		t.Fatalf("want no-token error on fresh alias without --token, got %v", err)
	}
	cfg, _ := loadHostsConfig()
	if _, ok := cfg.Hosts["fresh"]; ok {
		t.Errorf("fresh failed login stored entry: %+v", cfg.Hosts["fresh"])
	}
}

func TestLoginRejectsEmptyApproveTokenFlag(t *testing.T) {
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv, _ := loginTLSServer(t)

	_, _, err := runLoginCmd(t, []string{
		"login", srv.URL, "--name", "box", "--token", "exo_op", "--approve-token", "  ", "--assume-yes",
	}, "")
	if err == nil {
		t.Fatal("empty --approve-token must fail")
	}
	cfg, _ := loadHostsConfig()
	if _, ok := cfg.Hosts["box"]; ok {
		t.Errorf("failed login stored entry: %+v", cfg.Hosts["box"])
	}
}
