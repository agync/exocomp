package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// writeSpyExo writes a candidate binary that records every invocation in
// markerPath while otherwise acting like a healthy exocomp binary. Any test
// that proves a rejected binary never ran checks that markerPath stays absent.
func writeSpyExo(t *testing.T, path, ver, markerPath string) {
	t.Helper()
	body := fmt.Sprintf("#!/bin/sh\n"+
		"printf '%%s\\n' \"$*\" >> %q\n"+
		"case \"$1\" in\n"+
		"  version) printf '%%s\\n' %q ;;\n"+
		"  doctor) exit 0 ;;\n"+
		"  *) exit 0 ;;\n"+
		"esac\n", markerPath, ver)
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("write spy exo %s: %v", path, err)
	}
}

func sha256HexFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeTextFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func assertNotStagedOrExecuted(t *testing.T, data, live, oldBytes, markerPath string) {
	t.Helper()
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		got, _ := os.ReadFile(markerPath)
		t.Fatalf("tampered binary was executed (marker %s exists): %s", markerPath, string(got))
	}
	if !bytes.Equal(readBytes(t, live), []byte(oldBytes)) {
		t.Fatal("live binary changed despite rejected provenance")
	}
	stray, _ := filepath.Glob(filepath.Join(filepath.Dir(live), stagedBinPre+"*"))
	if len(stray) != 0 {
		t.Fatalf("staged binary must not be created on rejected provenance: %v", stray)
	}
	wfDirs, _ := filepath.Glob(filepath.Join(data, "exocomp", upgradeSubdir, upgradeIDPre+"*"))
	if len(wfDirs) != 0 {
		t.Fatalf("workflow snapshot dir must not be created on rejected provenance: %v", wfDirs)
	}
}

func withStubCosign(t *testing.T, fn func(ctx context.Context, args []string) error) {
	t.Helper()
	orig := runCosignVerify
	runCosignVerify = fn
	t.Cleanup(func() { runCosignVerify = orig })
}

func TestUpgradeCLIHelpListsProvenanceFlags(t *testing.T) {
	out, err := run(t, "upgrade", "--help")
	if err != nil {
		t.Fatalf("upgrade --help: %v\n%s", err, out)
	}
	for _, want := range []string{
		"--checksum",
		"--bundle",
		"--trusted-root",
		"--cert-issuer",
		"--cert-identity-regexp",
		defaultCertIssuer,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("upgrade --help missing %q:\n%s", want, out)
		}
	}
}

func TestUpgradePlainCompatibilityWithoutProvenanceFlags(t *testing.T) {
	_, live := upgradeFixture(t, "1.0.0")
	withStubCosign(t, func(_ context.Context, _ []string) error {
		t.Fatal("runCosignVerify must not run when --bundle is omitted")
		return nil
	})

	newBin := filepath.Join(t.TempDir(), "new")
	writeFakeExo(t, newBin, "2.0.0")
	want := readBytes(t, newBin)

	var out bytes.Buffer
	if err := upgradeWithOptions(context.Background(), &out, live, newBin, upgradeOptions{}); err != nil {
		t.Fatalf("plain upgradeWithOptions failed: %v\n%s", err, out.String())
	}
	if !bytes.Equal(readBytes(t, live), want) {
		t.Fatal("plain upgradeWithOptions did not swap binary")
	}
}

func TestUpgradeTrustedRootRequiresBundle(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	old := string(readBytes(t, live))
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	cand := filepath.Join(dir, "exocomp")
	writeSpyExo(t, cand, "2.0.0", marker)
	rootJSON := writeTextFile(t, filepath.Join(dir, "trusted-root.json"), "{}")

	var out bytes.Buffer
	err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		TrustedRootPath: rootJSON,
	})
	if err == nil || !strings.Contains(err.Error(), "--trusted-root requires --bundle") {
		t.Fatalf("want --trusted-root requires --bundle error, got %v", err)
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)

	cliOut, cliErr := run(t, "upgrade", "--trusted-root", rootJSON, cand)
	if cliErr == nil || !strings.Contains(cliErr.Error(), "--trusted-root requires --bundle") {
		t.Fatalf("CLI want --trusted-root requires --bundle error, got %v\n%s", cliErr, cliOut)
	}
}

func TestUpgradeChecksumValidFormatsSucceed(t *testing.T) {
	cases := []struct {
		name    string
		binName string
		format  func(digest string) string
	}{
		{
			name:    "gnu-text",
			binName: "exocomp-v0.7.0",
			format:  func(d string) string { return d + "  exocomp\n" },
		},
		{
			name:    "gnu-binary",
			binName: "exocomp",
			format:  func(d string) string { return strings.ToUpper(d) + " *exocomp\n" },
		},
		{
			name:    "bare-digest",
			binName: "exocomp",
			format:  func(d string) string { return d + "\n" },
		},
		{
			name:    "multi-entry-sums",
			binName: "exocomp",
			format: func(d string) string {
				other := strings.Repeat("0", 64)
				return other + "  MANIFEST.json\n" + d + "  exocomp\n"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, live := upgradeFixture(t, "1.0.0")
			dir := t.TempDir()
			cand := filepath.Join(dir, tc.binName)
			writeFakeExo(t, cand, "2.0.0")
			digest := sha256HexFile(t, cand)
			checksumFile := writeTextFile(t, filepath.Join(dir, "exocomp.sha256"), tc.format(digest))

			var out bytes.Buffer
			if err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
				ChecksumPath: checksumFile,
			}); err != nil {
				t.Fatalf("upgrade with %s checksum failed: %v\n%s", tc.name, err, out.String())
			}
			if !strings.Contains(out.String(), "sha256 checksum verified") {
				t.Errorf("expected checksum confirmation in output:\n%s", out.String())
			}
			if !bytes.Equal(readBytes(t, live), readBytes(t, cand)) {
				t.Fatal("live binary was not swapped after valid checksum")
			}
		})
	}
}

func TestUpgradeChecksumMismatchNeverStagesOrExecutesBinary(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	old := string(readBytes(t, live))

	dir := t.TempDir()
	marker := filepath.Join(dir, "spy-ran")
	cand := filepath.Join(dir, "exocomp")
	writeSpyExo(t, cand, "2.0.0", marker)

	wrong := strings.Repeat("a", 64)
	checksumFile := writeTextFile(t, filepath.Join(dir, "exocomp.sha256"), wrong+"  exocomp\n")

	var out bytes.Buffer
	err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		ChecksumPath: checksumFile,
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("want sha256 mismatch error, got %v", err)
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)
}

func TestUpgradeMalformedChecksumFailsClosed(t *testing.T) {
	validDigest := strings.Repeat("a", 64)
	cases := []struct {
		name    string
		content string
	}{
		{name: "empty", content: "  \n\n"},
		{name: "short-hex", content: "deadbeef  exocomp\n"},
		{name: "long-hex", content: validDigest + "0  exocomp\n"},
		{name: "non-hex", content: strings.Repeat("z", 64) + "  exocomp\n"},
		{name: "missing-filename", content: validDigest + "  \n"},
		{name: "missing-filename-star", content: validDigest + " *\n"},
		{name: "leading-space", content: " " + validDigest + "  exocomp\n"},
		{name: "multi-entry-missing-target", content: validDigest + "  other-file\n" + validDigest + "  MANIFEST.json\n"},
		{name: "multi-entry-duplicate-target", content: validDigest + "  exocomp\n" + validDigest + "  ./exocomp\n"},
		{name: "multi-entry-bare-line", content: validDigest + "\n" + validDigest + "  exocomp\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, live := upgradeFixture(t, "1.0.0")
			old := string(readBytes(t, live))

			dir := t.TempDir()
			marker := filepath.Join(dir, "spy-ran")
			cand := filepath.Join(dir, "exocomp")
			writeSpyExo(t, cand, "2.0.0", marker)
			checksumFile := writeTextFile(t, filepath.Join(dir, "bad.sha256"), tc.content)

			var out bytes.Buffer
			err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
				ChecksumPath: checksumFile,
			})
			if err == nil {
				t.Fatalf("expected malformed checksum (%s) to fail", tc.name)
			}
			assertNotStagedOrExecuted(t, data, live, old, marker)
		})
	}
}

func TestUpgradeBundleOnlineCosignArgs(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	dir := t.TempDir()
	cand := filepath.Join(dir, "exocomp")
	writeFakeExo(t, cand, "2.0.0")
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")

	var gotArgs []string
	var verifiedTargetDigest string
	withStubCosign(t, func(_ context.Context, args []string) error {
		gotArgs = append([]string(nil), args...)
		verifiedTargetDigest = sha256HexFile(t, args[len(args)-1])
		return nil
	})

	var out bytes.Buffer
	if err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		BundlePath: bundle,
	}); err != nil {
		t.Fatalf("upgrade with bundle failed: %v\n%s", err, out.String())
	}

	if len(gotArgs) < 1 {
		t.Fatal("cosign stub did not capture args")
	}
	verifiedTarget := gotArgs[len(gotArgs)-1]
	if verifiedTarget == cand || !strings.HasPrefix(verifiedTarget, data) || filepath.Base(verifiedTarget) != filepath.Base(cand) {
		t.Fatalf("cosign verified %q, want private candidate copy under %q", verifiedTarget, data)
	}
	if verifiedTargetDigest != sha256HexFile(t, cand) {
		t.Fatal("cosign target bytes diverged from candidate binary")
	}
	wantPrefix := []string{
		"verify-blob",
		"--bundle", bundle,
		"--certificate-oidc-issuer", defaultCertIssuer,
		"--certificate-identity-regexp", defaultCertIdentityRegexp,
	}
	if !reflect.DeepEqual(gotArgs[:len(gotArgs)-1], wantPrefix) {
		t.Fatalf("online cosign args =\n  %q\nwant prefix\n  %q", gotArgs[:len(gotArgs)-1], wantPrefix)
	}
	if !strings.Contains(out.String(), "sigstore bundle verified") {
		t.Errorf("expected sigstore confirmation in output:\n%s", out.String())
	}
}

func TestUpgradeBundleOfflineTrustedRootCosignArgs(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	dir := t.TempDir()
	cand := filepath.Join(dir, "exocomp")
	writeFakeExo(t, cand, "2.0.0")
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")
	trustedRoot := writeTextFile(t, filepath.Join(dir, "trusted-root.json"), "{}")

	const customIssuer = "https://issuer.example.test"
	const customID = `^https://example\.test/release\.yml@refs/tags/v[^/]+$`

	var gotArgs []string
	withStubCosign(t, func(_ context.Context, args []string) error {
		gotArgs = append([]string(nil), args...)
		return nil
	})

	var out bytes.Buffer
	if err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		BundlePath:         bundle,
		TrustedRootPath:    trustedRoot,
		CertIssuer:         customIssuer,
		CertIdentityRegexp: customID,
	}); err != nil {
		t.Fatalf("offline upgrade with trusted root failed: %v\n%s", err, out.String())
	}

	if len(gotArgs) < 1 {
		t.Fatal("cosign stub did not capture args")
	}
	verifiedTarget := gotArgs[len(gotArgs)-1]
	if verifiedTarget == cand || !strings.HasPrefix(verifiedTarget, data) || filepath.Base(verifiedTarget) != filepath.Base(cand) {
		t.Fatalf("cosign verified %q, want private candidate copy under %q", verifiedTarget, data)
	}
	wantPrefix := []string{
		"verify-blob",
		"--bundle", bundle,
		"--certificate-oidc-issuer", customIssuer,
		"--certificate-identity-regexp", customID,
		"--offline",
		"--trusted-root", trustedRoot,
	}
	if !reflect.DeepEqual(gotArgs[:len(gotArgs)-1], wantPrefix) {
		t.Fatalf("offline cosign args =\n  %q\nwant prefix\n  %q", gotArgs[:len(gotArgs)-1], wantPrefix)
	}
}

func TestUpgradeBundleFailureNeverStagesOrExecutesSpyBinary(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	old := string(readBytes(t, live))

	dir := t.TempDir()
	marker := filepath.Join(dir, "spy-ran")
	cand := filepath.Join(dir, "exocomp")
	writeSpyExo(t, cand, "2.0.0", marker)
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")

	withStubCosign(t, func(_ context.Context, _ []string) error {
		return errors.New("signature verification failed")
	})

	var out bytes.Buffer
	err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		BundlePath: bundle,
	})
	if err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("want bundle failure error, got %v", err)
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)
}

func TestUpgradeChecksumAndBundleBothEnforced(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	old := string(readBytes(t, live))

	dir := t.TempDir()
	marker := filepath.Join(dir, "spy-ran")
	cand := filepath.Join(dir, "exocomp")
	writeSpyExo(t, cand, "2.0.0", marker)
	goodSum := writeTextFile(t, filepath.Join(dir, "good.sha256"), sha256HexFile(t, cand)+"  exocomp\n")
	badSum := writeTextFile(t, filepath.Join(dir, "bad.sha256"), strings.Repeat("b", 64)+"  exocomp\n")
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")

	cosignCalled := false
	withStubCosign(t, func(_ context.Context, _ []string) error {
		cosignCalled = true
		return nil
	})

	var out bytes.Buffer
	err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		ChecksumPath: badSum,
		BundlePath:   bundle,
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("want sha256 mismatch error, got %v", err)
	}
	if cosignCalled {
		t.Fatal("cosign must not run after checksum already failed")
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)

	withStubCosign(t, func(_ context.Context, _ []string) error {
		return errors.New("bad signature")
	})
	err = upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		ChecksumPath: goodSum,
		BundlePath:   bundle,
	})
	if err == nil || !strings.Contains(err.Error(), "bad signature") {
		t.Fatalf("want bundle failure after valid checksum, got %v", err)
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)
}

func TestUpgradeMissingCosignFailsClosed(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	old := string(readBytes(t, live))

	dir := t.TempDir()
	marker := filepath.Join(dir, "spy-ran")
	cand := filepath.Join(dir, "exocomp")
	writeSpyExo(t, cand, "2.0.0", marker)
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")

	t.Setenv("PATH", t.TempDir())

	var out bytes.Buffer
	err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		BundlePath: bundle,
	})
	if err == nil || !strings.Contains(err.Error(), "cosign not found") {
		t.Fatalf("want missing cosign error, got %v", err)
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)
}

func TestUpgradeDefaultCosignSubprocessExitCode(t *testing.T) {
	data, live := upgradeFixture(t, "1.0.0")
	old := string(readBytes(t, live))

	dir := t.TempDir()
	fakeBinDir := filepath.Join(dir, "fakebin")
	if err := os.MkdirAll(fakeBinDir, 0o700); err != nil {
		t.Fatalf("mkdir fakebin: %v", err)
	}
	argvLog := filepath.Join(dir, "cosign.args")
	fakeCosign := filepath.Join(fakeBinDir, "cosign")
	script := fmt.Sprintf("#!/bin/sh\n"+
		"printf '%%s\\n' \"$*\" > %q\n"+
		"if [ \"${FAKE_COSIGN_FAIL:-0}\" = \"1\" ]; then\n"+
		"  echo 'tlog verification error' >&2\n"+
		"  exit 1\n"+
		"fi\n"+
		"exit 0\n", argvLog)
	if err := os.WriteFile(fakeCosign, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake cosign: %v", err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	marker := filepath.Join(dir, "spy-ran")
	cand := filepath.Join(dir, "exocomp")
	writeSpyExo(t, cand, "2.0.0", marker)
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")
	trustedRoot := writeTextFile(t, filepath.Join(dir, "trusted-root.json"), "{}")

	// Failure path via real subprocess exit code 1: spy binary never runs.
	t.Setenv("FAKE_COSIGN_FAIL", "1")
	var out bytes.Buffer
	err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		BundlePath:      bundle,
		TrustedRootPath: trustedRoot,
	})
	if err == nil || !strings.Contains(err.Error(), "tlog verification error") {
		t.Fatalf("want cosign subprocess stderr error, got %v", err)
	}
	assertNotStagedOrExecuted(t, data, live, old, marker)

	// Success path via real subprocess exit code 0: verify exact args reached cosign.
	t.Setenv("FAKE_COSIGN_FAIL", "0")
	out.Reset()
	if err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		BundlePath:      bundle,
		TrustedRootPath: trustedRoot,
	}); err != nil {
		t.Fatalf("upgrade with fake cosign exit 0 failed: %v\n%s", err, out.String())
	}
	gotCmdline := string(readBytes(t, argvLog))
	for _, want := range []string{"verify-blob", "--bundle " + bundle, "--offline", "--trusted-root " + trustedRoot} {
		if !strings.Contains(gotCmdline, want) {
			t.Errorf("fake cosign argv %q missing %q", gotCmdline, want)
		}
	}
	if !strings.Contains(gotCmdline, ".upgrade-verify-") || !strings.HasSuffix(strings.TrimSpace(gotCmdline), "/exocomp") {
		t.Errorf("fake cosign argv %q should pass private verified candidate copy", gotCmdline)
	}
}

func TestUpgradeCLIRefusesEmptyProvenanceAndUnbundledCertFlags(t *testing.T) {
	dir := t.TempDir()
	cand := filepath.Join(dir, "exocomp")
	writeFakeExo(t, cand, "2.0.0")
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"empty checksum", []string{"upgrade", "--checksum", "", cand}, "--checksum cannot be empty"},
		{"whitespace checksum", []string{"upgrade", "--checksum", "   ", cand}, "--checksum cannot be empty"},
		{"empty bundle", []string{"upgrade", "--bundle", "", cand}, "--bundle cannot be empty"},
		{"empty trusted root", []string{"upgrade", "--bundle", bundle, "--trusted-root", "", cand}, "--trusted-root cannot be empty"},
		{"empty cert issuer", []string{"upgrade", "--bundle", bundle, "--cert-issuer", "", cand}, "--cert-issuer cannot be empty"},
		{"empty cert id regexp", []string{"upgrade", "--bundle", bundle, "--cert-identity-regexp", "", cand}, "--cert-identity-regexp cannot be empty"},
		{"cert issuer without bundle", []string{"upgrade", "--cert-issuer", "https://issuer.example.test", cand}, "--cert-issuer requires --bundle"},
		{"cert issuer default without bundle", []string{"upgrade", "--cert-issuer", defaultCertIssuer, cand}, "--cert-issuer requires --bundle"},
		{"cert id regexp without bundle", []string{"upgrade", "--cert-identity-regexp", `^https://example\.test/`, cand}, "--cert-identity-regexp requires --bundle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if out, err := run(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run(%v) err=%v out=%s, want %q", tc.args, err, out, tc.want)
			}
		})
	}
}

func TestUpgradeTOCTOUSwapAfterVerifyNeverStagesTamperedBytes(t *testing.T) {
	_, live := upgradeFixture(t, "1.0.0")
	dir := t.TempDir()
	cand := filepath.Join(dir, "exocomp")
	writeFakeExo(t, cand, "2.0.0-verified")
	wantBytes := readBytes(t, cand)

	checksumFile := writeTextFile(t, filepath.Join(dir, "exocomp.sha256"), sha256HexFile(t, cand)+"  exocomp\n")
	bundle := writeTextFile(t, filepath.Join(dir, "exocomp.sigstore.json"), "{}")
	evilMarker := filepath.Join(dir, "evil-ran")

	withStubCosign(t, func(_ context.Context, _ []string) error {
		// Simulate an attacker swapping cand after copy+checksum and during verification.
		writeSpyExo(t, cand, "2.0.0-evil", evilMarker)
		return nil
	})

	var out bytes.Buffer
	if err := upgradeWithOptions(context.Background(), &out, live, cand, upgradeOptions{
		ChecksumPath: checksumFile,
		BundlePath:   bundle,
	}); err != nil {
		t.Fatalf("upgrade failed: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(evilMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("swapped binary was executed instead of verified candidate bytes")
	}
	if !bytes.Equal(readBytes(t, live), wantBytes) {
		t.Fatal("live binary does not match verified candidate bytes after TOCTOU swap attempt")
	}
}

func TestDefaultCertIdentityRegexpMatchesReleaseRefs(t *testing.T) {
	re := regexp.MustCompile(defaultCertIdentityRegexp)
	wantMatch := []string{
		"https://github.com/agync/exocomp/.github/workflows/release.yml@refs/heads/main",
		"https://github.com/agync/exocomp/.github/workflows/release.yml@refs/tags/v0.6.1",
	}
	for _, id := range wantMatch {
		if !re.MatchString(id) {
			t.Errorf("defaultCertIdentityRegexp %q failed to match %q", defaultCertIdentityRegexp, id)
		}
	}
	wantReject := []string{
		"https://github.com/agync/exocomp/.github/workflows/release.yml@refs/heads/main-evil",
		"https://github.com/agync/exocomp/.github/workflows/release.yml@refs/heads/feat/evil",
		"https://github.com/agync/exocomp/.github/workflows/release.yml@refs/tags/v0.6.1/evil",
		"https://github.com/other/exocomp/.github/workflows/release.yml@refs/heads/main",
	}
	for _, id := range wantReject {
		if re.MatchString(id) {
			t.Errorf("defaultCertIdentityRegexp %q matched untrusted identity %q", defaultCertIdentityRegexp, id)
		}
	}
}
