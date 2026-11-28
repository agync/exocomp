package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	defaultCertIssuer         = "https://token.actions.githubusercontent.com"
	defaultCertIdentityRegexp = `^https://github\.com/agync/exocomp/\.github/workflows/release\.yml@refs/(heads/main|tags/v[^/]+)$`
)

// upgradeOptions configures optional pre-stage provenance verification for
// `exocomp upgrade`. Leaving ChecksumPath and BundlePath empty preserves plain
// zero-ceremony upgrades.
type upgradeOptions struct {
	ChecksumPath       string
	BundlePath         string
	TrustedRootPath    string
	CertIssuer         string
	CertIdentityRegexp string
}

// runCosignVerify invokes `cosign` with the constructed `verify-blob`
// arguments. Tests replace it to verify online/offline arguments and failure
// handling without network access or an external cosign binary.
var runCosignVerify = defaultRunCosignVerify

func defaultRunCosignVerify(ctx context.Context, args []string) error {
	bin, err := exec.LookPath("cosign")
	if err != nil {
		return fmt.Errorf("upgrade: cosign not found on PATH (required for --bundle verification): %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(errb.String())
		if detail == "" {
			detail = strings.TrimSpace(out.String())
		}
		if detail != "" {
			return fmt.Errorf("upgrade: cosign verify-blob failed: %w: %s", err, firstLine([]byte(detail)))
		}
		return fmt.Errorf("upgrade: cosign verify-blob failed: %w", err)
	}
	return nil
}

func validateUpgradeOptions(opts upgradeOptions) error {
	if opts.TrustedRootPath != "" && opts.BundlePath == "" {
		return errors.New("upgrade: --trusted-root requires --bundle")
	}
	if opts.CertIssuer != "" && opts.CertIssuer != defaultCertIssuer && opts.BundlePath == "" {
		return errors.New("upgrade: --cert-issuer requires --bundle")
	}
	if opts.CertIdentityRegexp != "" && opts.CertIdentityRegexp != defaultCertIdentityRegexp && opts.BundlePath == "" {
		return errors.New("upgrade: --cert-identity-regexp requires --bundle")
	}
	return nil
}

// verifyUpgradeProvenance verifies the candidate binary before `stage` copies
// it beside the live binary or `verify` executes it. Verification fails closed
// whenever --checksum or --bundle is supplied.
func verifyUpgradeProvenance(ctx context.Context, out io.Writer, src string, opts upgradeOptions) error {
	if err := validateUpgradeOptions(opts); err != nil {
		return err
	}
	if opts.ChecksumPath == "" && opts.BundlePath == "" {
		return nil
	}

	if opts.ChecksumPath != "" {
		checksumPath, err := resolveRegularFile(opts.ChecksumPath, "--checksum")
		if err != nil {
			return err
		}
		if err := verifyFileSHA256(src, checksumPath); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "provenance: sha256 checksum verified (%s)\n", checksumPath)
	}

	if opts.BundlePath != "" {
		bundlePath, err := resolveRegularFile(opts.BundlePath, "--bundle")
		if err != nil {
			return err
		}
		issuer := opts.CertIssuer
		if issuer == "" {
			issuer = defaultCertIssuer
		}
		if strings.TrimSpace(issuer) == "" {
			return errors.New("upgrade: --cert-issuer cannot be empty")
		}
		identityRegexp := opts.CertIdentityRegexp
		if identityRegexp == "" {
			identityRegexp = defaultCertIdentityRegexp
		}
		if strings.TrimSpace(identityRegexp) == "" {
			return errors.New("upgrade: --cert-identity-regexp cannot be empty")
		}

		args := []string{
			"verify-blob",
			"--bundle", bundlePath,
			"--certificate-oidc-issuer", issuer,
			"--certificate-identity-regexp", identityRegexp,
		}
		if opts.TrustedRootPath != "" {
			trustedRootPath, err := resolveRegularFile(opts.TrustedRootPath, "--trusted-root")
			if err != nil {
				return err
			}
			args = append(args, "--offline", "--trusted-root", trustedRootPath)
		}
		args = append(args, src)

		if err := runCosignVerify(ctx, args); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "provenance: sigstore bundle verified (%s)\n", bundlePath)
	}

	return nil
}

func resolveRegularFile(path, flagName string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("upgrade: resolve %s path: %w", flagName, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("upgrade: %s file %s: %w", flagName, abs, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("upgrade: %s file %s is not a regular file", flagName, abs)
	}
	return abs, nil
}

type checksumEntry struct {
	digest []byte
	name   string
}

func verifyFileSHA256(src, checksumPath string) error {
	expected, err := parseChecksumFile(checksumPath, filepath.Base(src))
	if err != nil {
		return err
	}
	actual, err := hashFileSHA256(src)
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, expected) {
		return fmt.Errorf("upgrade: sha256 mismatch for %s: got %x, want %x", src, actual, expected)
	}
	return nil
}

func parseChecksumFile(checksumPath, targetBase string) ([]byte, error) {
	f, err := os.Open(checksumPath)
	if err != nil {
		return nil, fmt.Errorf("upgrade: open checksum file %s: %w", checksumPath, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var entries []checksumEntry
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		entry, err := parseChecksumLine(line, checksumPath)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("upgrade: read checksum file %s: %w", checksumPath, err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("upgrade: checksum file %s contains no checksums", checksumPath)
	}
	if len(entries) == 1 {
		return entries[0].digest, nil
	}

	var matched []checksumEntry
	for _, e := range entries {
		if e.name == "" {
			return nil, fmt.Errorf("upgrade: malformed multi-line checksum file %s: missing filename", checksumPath)
		}
		if filepath.Base(e.name) == targetBase {
			matched = append(matched, e)
		}
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("upgrade: no checksum entry matching %q in %s", targetBase, checksumPath)
	}
	if len(matched) > 1 {
		return nil, fmt.Errorf("upgrade: ambiguous checksum entries matching %q in %s", targetBase, checksumPath)
	}
	return matched[0].digest, nil
}

func parseChecksumLine(line, checksumPath string) (checksumEntry, error) {
	const hexLen = sha256.Size * 2
	if len(line) < hexLen {
		return checksumEntry{}, fmt.Errorf("upgrade: malformed checksum line in %s", checksumPath)
	}
	digest, err := hex.DecodeString(line[:hexLen])
	if err != nil || len(digest) != sha256.Size {
		return checksumEntry{}, fmt.Errorf("upgrade: malformed checksum digest in %s", checksumPath)
	}
	if len(line) == hexLen {
		return checksumEntry{digest: digest}, nil
	}
	if line[hexLen] != ' ' && line[hexLen] != '\t' {
		return checksumEntry{}, fmt.Errorf("upgrade: malformed checksum line in %s", checksumPath)
	}
	rest := line[hexLen:]
	switch {
	case strings.HasPrefix(rest, "  "):
		rest = rest[2:]
	case strings.HasPrefix(rest, " *"):
		rest = rest[2:]
	default:
		rest = strings.TrimLeft(rest, " \t")
	}
	if strings.TrimSpace(rest) == "" {
		return checksumEntry{}, fmt.Errorf("upgrade: malformed checksum line (missing filename) in %s", checksumPath)
	}
	return checksumEntry{digest: digest, name: rest}, nil
}

func hashFileSHA256(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("upgrade: open candidate binary %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, fmt.Errorf("upgrade: hash candidate binary %s: %w", path, err)
	}
	return h.Sum(nil), nil
}
