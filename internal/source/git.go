package source

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"
)

// GitBinary is the pinned tool this package shells out to.
const GitBinary = "git"

// ForgeHost returns the SSH host a git URL connects to, so a sync can pin that
// host's key from the recorded known_hosts store (Decision 0010). It
// returns "" for a URL that reaches no SSH host — a local path, or an explicit
// file/http/git transport — where there is no host key to verify. A port, when
// present, is dropped: the store keys a host by name, matching how it is
// recorded.
func ForgeHost(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(u, "ssh://"); ok {
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			rest = rest[at+1:]
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rest = rest[:slash]
		}
		if colon := strings.LastIndexByte(rest, ':'); colon >= 0 {
			rest = rest[:colon]
		}
		return rest
	}
	// An explicit non-SSH transport carries no SSH host key.
	for _, p := range []string{"file://", "http://", "https://", "git://"} {
		if strings.HasPrefix(u, p) {
			return ""
		}
	}
	// scp-like syntax: [user@]host:path — the host ends at the first colon, and
	// that colon must come before any slash (a leading absolute path has none).
	colon := strings.IndexByte(u, ':')
	if colon < 0 {
		return ""
	}
	if slash := strings.IndexByte(u, '/'); slash >= 0 && slash < colon {
		return ""
	}
	host := u[:colon]
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	return host
}

// ValidRef reports whether ref can be handed to git as a ref: it may not start
// with "-", which git would read as an option on checkout and reset, and may
// not hold whitespace or a control character. Every face that stores or syncs a
// ref passes through Sync, which refuses one that is not.
func ValidRef(ref string) bool {
	if strings.HasPrefix(ref, "-") {
		return false
	}
	return !strings.ContainsFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// gitSchemes are the explicit transports git itself understands. A string
// starting (case-insensitively) with one of these is unambiguously a git URL —
// no local path begins with a "scheme://" prefix.
var gitSchemes = []string{"https://", "http://", "ssh://", "git://", "ftp://", "ftps://"}

// LooksLikeGitURL classifies raw as a git remote (true) or a filesystem path
// (false), so the single "Path or git URL" add-source field can route to the
// right handler without asking the operator to pick a kind. The rule, same
// idiom as ForgeHost above:
//
//  1. an explicit scheme prefix (https://, http://, ssh://, git://, ftp://,
//     ftps://), case-insensitively — always a URL; or
//  2. scp-like syntax [user@]host:path — a colon appears before any slash (so
//     an absolute path like /data/repo, or a relative one like a/b, never
//     matches: their first colon, if any, comes after a slash or not at all),
//     and the host-looking part before that colon either carries a "user@"
//     login (git@host:org/repo.git, the canonical case) or, with no "@",
//     contains a "." or is exactly "localhost" and is more than one
//     character (rules out a single drive-letter-like token before a colon).
//
// Everything else — empty string, a bare name, an absolute or relative path —
// is a path source.
//
// Known accepted false positive, documented rather than special-cased: a local
// path with no slash before a colon, whose pre-colon segment contains a dot
// (e.g. "notes.txt:backup"), misclassifies as a git URL. This is rare on Linux
// paths and fails safe — the operator sees the git-only fields appear instead
// of the path field and can fall back to an unambiguous absolute path.
func LooksLikeGitURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false
	}
	lower := strings.ToLower(u)
	for _, scheme := range gitSchemes {
		if strings.HasPrefix(lower, scheme) {
			return true
		}
	}

	colon := strings.IndexByte(u, ':')
	if colon < 0 {
		return false
	}
	if slash := strings.IndexByte(u, '/'); slash >= 0 && slash < colon {
		return false
	}

	host := u[:colon]
	if at := strings.LastIndex(host, "@"); at >= 0 {
		// A login prefix (git@host) is the canonical scp-like form regardless
		// of what the host part looks like.
		return true
	} else if len(host) > 1 && (strings.Contains(host, ".") || host == "localhost") {
		return true
	}
	return false
}

// SyncOptions drives one sync of a git source to a ref (branch, tag, commit),
// or to the remote's default branch when Ref is empty.
type SyncOptions struct {
	// Root is the checkout directory in the data volume (Locality.Root).
	Root string
	// URL is the clone URL.
	URL string
	// Ref is the branch, tag, or commit the control plane tracks. Empty tracks
	// the remote's default branch (refs/remotes/origin/HEAD).
	Ref string
	// DeployKeyPEM is the OpenSSH private key opened from the envelope, held
	// only for the length of this call. Empty syncs a public repo.
	DeployKeyPEM []byte
	// KnownHostsFile, when set, turns on strict host-key checking against it;
	// empty accepts a new host key on first contact (TOFU) and is the quick
	// path the path localities never need.
	KnownHostsFile string
	// Signed requires a good signature on the ref before the checkout advances
	// (the ansible-pull trust anchor). A ref that does not verify fails the sync.
	Signed bool
	// AllowedSignersFile is git's SSH allowed-signers file, needed to verify an
	// SSH-signed tag or commit. Empty fails closed when Signed is true.
	AllowedSignersFile string
	// Git overrides the binary. Empty resolves git on PATH.
	Git string
}

// SyncResult is what a completed sync landed on.
type SyncResult struct {
	// Ref is the configured ref ("" when tracking the remote default branch).
	Ref string
	// ResolvedRef is the concrete ref synced (e.g. "trunk" when Ref is "").
	ResolvedRef string
	SHA         string
	// Skipped is true when a commit-locked source already matched HEAD with a
	// clean working tree (zero network calls).
	Skipped bool
}

// Sync brings Root to the configured ref (or the remote default branch when Ref
// is empty): it skips fetching when locked to a commit SHA that already matches
// HEAD, clones on first use, fetches otherwise, verifies the target's signature
// when required, then checks out detached and reports the resolved commit.
// Correctness is decided by git's exit codes; captured output only enriches an
// error message.
//
// The deploy key is written to a 0700 file for the length of the call and
// removed on return — never left on disk, never placed in argv or the process
// environment beyond GIT_SSH_COMMAND's -i path.
func Sync(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	if opts.Root == "" {
		return SyncResult{}, fmt.Errorf("source: sync: empty checkout root")
	}
	ref := strings.TrimSpace(opts.Ref)
	if ref != "" && !ValidRef(ref) {
		return SyncResult{}, fmt.Errorf("source: sync %s: %q is not a git ref", opts.Root, ref)
	}
	git := opts.Git
	if git == "" {
		resolved, err := exec.LookPath(GitBinary)
		if err != nil {
			return SyncResult{}, fmt.Errorf("source: sync: %w", err)
		}
		git = resolved
	}

	sshCommand, cleanup, err := opts.sshCommand()
	if err != nil {
		return SyncResult{}, err
	}
	defer cleanup()

	run := func(dir string, args ...string) (string, error) {
		return runGit(ctx, git, dir, sshCommand, args...)
	}

	cloned, err := isGitDir(opts.Root)
	if err != nil {
		return SyncResult{}, err
	}

	// Fast path for a commit-locked source already checked out: skip all network
	// calls. Still verify the signature when Signed (fail closed, local only) and
	// reset/clean if the working tree was dirtied.
	if cloned && ref != "" {
		if head, matched := matchesLockedCommit(run, opts.Root, ref); matched {
			if opts.Signed {
				if err := verifyRef(ctx, git, opts, head, sshCommand); err != nil {
					return SyncResult{}, err
				}
			}
			status, err := run(opts.Root, "status", "--porcelain", "--ignored", "--untracked-files=all")
			if err != nil {
				return SyncResult{}, err
			}
			if strings.TrimSpace(status) == "" {
				return SyncResult{Ref: ref, ResolvedRef: ref, SHA: head, Skipped: true}, nil
			}
			if _, err := run(opts.Root, "reset", "--hard", head); err != nil {
				return SyncResult{}, err
			}
			if _, err := run(opts.Root, "clean", "-fdx"); err != nil {
				return SyncResult{}, err
			}
			return SyncResult{Ref: ref, ResolvedRef: ref, SHA: head, Skipped: false}, nil
		}
	}

	needFetch := true
	if !cloned {
		if err := os.MkdirAll(filepath.Dir(opts.Root), 0o700); err != nil {
			return SyncResult{}, fmt.Errorf("source: sync: sources dir: %w", err)
		}
		if _, err := run("", "clone", "--no-checkout", "--", opts.URL, opts.Root); err != nil {
			return SyncResult{}, err
		}
		needFetch = false
	} else if isHexSHA(ref) {
		// Full SHA already present in the local object DB needs no fetch.
		if _, err := run(opts.Root, "cat-file", "-e", ref+"^{commit}"); err == nil {
			needFetch = false
		}
	}

	if needFetch {
		if _, err := run(opts.Root, "fetch", "--tags", "--prune", "origin"); err != nil {
			return SyncResult{}, err
		}
	}
	if isHexSHA(ref) {
		if _, err := run(opts.Root, "cat-file", "-e", ref+"^{commit}"); err != nil {
			if _, ferr := run(opts.Root, "fetch", "origin", ref); ferr != nil {
				return SyncResult{}, ferr
			}
		}
	}

	target, resolvedRef, err := resolveSyncTarget(run, opts.Root, ref)
	if err != nil {
		return SyncResult{}, err
	}

	if opts.Signed {
		if err := verifyRef(ctx, git, opts, target, sshCommand); err != nil {
			return SyncResult{}, err
		}
	}

	// Detach onto the resolved target, then hard-reset so a force-pushed branch
	// or a dirty tree from a prior run cannot leave stray files the run would read.
	if _, err := run(opts.Root, "checkout", "--detach", "--force", target); err != nil {
		return SyncResult{}, err
	}
	if _, err := run(opts.Root, "reset", "--hard", target); err != nil {
		return SyncResult{}, err
	}
	if _, err := run(opts.Root, "clean", "-fdx"); err != nil {
		return SyncResult{}, err
	}

	sha, err := run(opts.Root, "rev-parse", "HEAD")
	if err != nil {
		return SyncResult{}, err
	}
	return SyncResult{Ref: ref, ResolvedRef: resolvedRef, SHA: strings.TrimSpace(sha)}, nil
}

// resolveSyncTarget maps a configured ref onto the git refspec Sync checks out.
// Empty tracks the remote default branch; bare and refs/heads/ branch names
// resolve through refs/remotes/origin/ so a clone's stale local branch cannot
// pin a run to an old commit.
func resolveSyncTarget(run func(string, ...string) (string, error), root, ref string) (target, resolvedRef string, err error) {
	if ref == "" {
		if _, herr := run(root, "remote", "set-head", "origin", "--auto"); herr != nil {
			return "", "", fmt.Errorf("source: sync %s: refresh remote default branch: %w", root, herr)
		}
		sym, serr := run(root, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
		if serr != nil {
			return "", "", fmt.Errorf("source: sync %s: cannot determine remote default branch: %w", root, serr)
		}
		target = strings.TrimSpace(sym)
		resolvedRef = strings.TrimPrefix(target, "refs/remotes/origin/")
		return target, resolvedRef, nil
	}
	if isHexSHA(ref) {
		return ref, ref, nil
	}
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		remoteRef := "refs/remotes/origin/" + branch
		if _, rerr := run(root, "show-ref", "--verify", "--quiet", remoteRef); rerr == nil {
			return remoteRef, ref, nil
		}
		return "", "", fmt.Errorf("source: sync %s: remote branch %q not found on origin", root, ref)
	}
	if strings.HasPrefix(ref, "refs/remotes/") || strings.HasPrefix(ref, "origin/") || strings.HasPrefix(ref, "refs/tags/") {
		return ref, ref, nil
	}
	remoteRef := "refs/remotes/origin/" + ref
	if _, rerr := run(root, "show-ref", "--verify", "--quiet", remoteRef); rerr == nil {
		return remoteRef, ref, nil
	}
	tagRef := "refs/tags/" + ref
	if _, rerr := run(root, "show-ref", "--verify", "--quiet", tagRef); rerr == nil {
		return tagRef, ref, nil
	}
	if isAbbrevHexSHA(ref) {
		if _, herr := run(root, "show-ref", "--verify", "--quiet", "refs/heads/"+ref); herr != nil {
			return ref, ref, nil
		}
	}
	return "", "", fmt.Errorf("source: sync %s: remote branch or tag %q not found on origin", root, ref)
}

// matchesLockedCommit reports whether ref is a commit SHA matching HEAD. An
// abbreviated SHA only matches when no branch or tag of the same name exists
// locally, so a hex-named branch still fetches from the remote.
func matchesLockedCommit(run func(string, ...string) (string, error), root, ref string) (head string, matched bool) {
	if isHexSHA(ref) {
		out, err := run(root, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return "", false
		}
		head = strings.TrimSpace(out)
		return head, strings.EqualFold(head, ref)
	}
	if !isAbbrevHexSHA(ref) {
		return "", false
	}
	for _, prefix := range []string{"refs/remotes/origin/", "refs/tags/", "refs/heads/"} {
		if _, err := run(root, "show-ref", "--verify", "--quiet", prefix+ref); err == nil {
			return "", false
		}
	}
	out, err := run(root, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", false
	}
	head = strings.TrimSpace(out)
	if !strings.HasPrefix(strings.ToLower(head), strings.ToLower(ref)) {
		return "", false
	}
	resolved, err := run(root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", false
	}
	return head, strings.EqualFold(strings.TrimSpace(resolved), head)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return len(s) > 0
}

func isHexSHA(s string) bool {
	return (len(s) == 40 || len(s) == 64) && isHex(s)
}

func isAbbrevHexSHA(s string) bool {
	return len(s) >= 7 && len(s) <= 39 && isHex(s)
}

// verifyRef requires a good signature on the resolved target: a signed tag
// first, falling back to a signed commit, so either the ansible-pull tag model
// or a commit-signing workflow satisfies the trust anchor. A target with no
// valid signature fails the sync — the bad commit cannot reach the fleet.
func verifyRef(ctx context.Context, git string, opts SyncOptions, target, sshCommand string) error {
	// Fail closed: a --signed source with no exocomp-owned allowed-signers must
	// never fall back to the ambient host git config. Whatever keys
	// that config happens to name — a permissive or attacker-influenced
	// allowedSignersFile — would decide the verdict, so a ref an attacker signed
	// gets accepted. Refuse rather than verify against trust exocomp does not own.
	if strings.TrimSpace(opts.AllowedSignersFile) == "" {
		return fmt.Errorf("source: sync %s: --signed requires an exocomp-owned allowed-signers file; "+
			"refusing to verify ref %q against the ambient git configuration", opts.Root, target)
	}

	// Pin verification to the SSH signature format and exocomp's own signers,
	// overriding any ambient gpg.format / allowedSignersFile the host config sets.
	config := []string{
		"-c", "gpg.format=ssh",
		"-c", "gpg.ssh.allowedSignersFile=" + opts.AllowedSignersFile,
	}

	tagArgs := append(append([]string{}, config...), "verify-tag", target)
	if _, err := runGit(ctx, git, opts.Root, sshCommand, tagArgs...); err == nil {
		return nil
	}
	commitArgs := append(append([]string{}, config...), "verify-commit", target)
	if _, err := runGit(ctx, git, opts.Root, sshCommand, commitArgs...); err == nil {
		return nil
	}
	return fmt.Errorf("source: sync %s: ref %q carries no verifiable signature; "+
		"refusing to advance a signed source to an unsigned ref", opts.Root, target)
}

// sshCommand writes the deploy key to a 0700 file and returns the
// GIT_SSH_COMMAND that uses it, plus a cleanup that removes the key. An empty
// key returns an empty command and a no-op cleanup: a public repo needs none.
func (opts SyncOptions) sshCommand() (string, func(), error) {
	noop := func() {}
	if len(opts.DeployKeyPEM) == 0 && opts.KnownHostsFile == "" {
		return "", noop, nil
	}

	parts := []string{"ssh", "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes"}
	cleanup := noop
	if len(opts.DeployKeyPEM) > 0 {
		dir, err := os.MkdirTemp("", "exocomp-deploykey-")
		if err != nil {
			return "", noop, fmt.Errorf("source: sync: key dir: %w", err)
		}
		cleanup = func() { _ = os.RemoveAll(dir) }
		keyPath := filepath.Join(dir, "id")
		if err := os.WriteFile(keyPath, opts.DeployKeyPEM, 0o600); err != nil {
			cleanup()
			return "", noop, fmt.Errorf("source: sync: write key: %w", err)
		}
		parts = append(parts, "-i", keyPath)
	}
	if opts.KnownHostsFile != "" {
		parts = append(parts, "-o", "StrictHostKeyChecking=yes",
			"-o", "UserKnownHostsFile="+opts.KnownHostsFile)
	} else {
		parts = append(parts, "-o", "StrictHostKeyChecking=accept-new")
	}
	return strings.Join(parts, " "), cleanup, nil
}

// runGit runs one git command, returning its combined output. A non-zero exit
// is an error carrying that output; success returns stdout. The environment is
// deliberately minimal: git reads no operator config, and GIT_SSH_COMMAND is the
// only channel the deploy key travels.
func runGit(ctx context.Context, git, dir, sshCommand string, args ...string) (string, error) {
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, git, full...)
	cmd.Env = gitEnv(sshCommand)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("source: git %s: %w: %s",
			strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// gitEnv is the environment git runs under: PATH and HOME from the parent so ssh
// and the key agent resolve, the terminal prompts disabled so a missing
// credential fails instead of hanging, and GIT_SSH_COMMAND carrying the key.
func gitEnv(sshCommand string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"GIT_TERMINAL_PROMPT=0",
	}
	if sshCommand != "" {
		env = append(env, "GIT_SSH_COMMAND="+sshCommand)
	}
	return env
}

// isGitDir reports whether root is already a git working tree.
func isGitDir(root string) (bool, error) {
	info, err := os.Stat(filepath.Join(root, ".git"))
	if err == nil {
		return info.IsDir(), nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("source: stat %s: %w", root, err)
}
