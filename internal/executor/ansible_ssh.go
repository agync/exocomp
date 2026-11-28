package executor

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

const (
	fleetAgentSocketName    = "a.sock"
	fleetKnownHostsFileName = "known_hosts"
	ansibleSSHArgsEnv       = "ANSIBLE_SSH_ARGS"
	sshAuthSockEnv          = "SSH_AUTH_SOCK"
)

// startFleetSSHAgent parses keyPEM into an in-memory ssh-agent keyring, zeroes
// the copied PEM slice immediately, and serves the agent over a 0600 AF_UNIX
// socket inside privateDir. Nothing is written to disk beyond the socket node.
func startFleetSSHAgent(privateDir string, keyPEM []byte) (string, func(), error) {
	sockPath := filepath.Join(privateDir, fleetAgentSocketName)
	if len(sockPath) >= unixPathMax {
		return "", nil, fmt.Errorf(
			"executor: ansible: ssh agent socket path %q is %d bytes (AF_UNIX max %d)",
			sockPath, len(sockPath), unixPathMax-1)
	}

	keyCopy := bytes.Clone(keyPEM)
	raw, err := ssh.ParseRawPrivateKey(keyCopy)
	clear(keyCopy)
	if err != nil {
		return "", nil, fmt.Errorf("executor: ansible: parse fleet ssh key: %w", err)
	}
	if !supportedFleetPrivateKey(raw) {
		clearRawPrivateKey(raw)
		return "", nil, fmt.Errorf("executor: ansible: unsupported fleet ssh key type %T", raw)
	}

	ring := agent.NewKeyring()
	if err := ring.Add(agent.AddedKey{PrivateKey: raw, Comment: "exocomp-fleet"}); err != nil {
		clearRawPrivateKey(raw)
		return "", nil, fmt.Errorf("executor: ansible: load fleet ssh key: %w", err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = ring.RemoveAll()
		clearRawPrivateKey(raw)
		return "", nil, fmt.Errorf("executor: ansible: listen ssh agent: %w", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = ring.RemoveAll()
		clearRawPrivateKey(raw)
		return "", nil, fmt.Errorf("executor: ansible: chmod ssh agent socket: %w", err)
	}

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		conns  = make(map[net.Conn]struct{})
		closed bool
		once   sync.Once
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = struct{}{}
			mu.Unlock()

			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(conns, c)
					mu.Unlock()
					_ = c.Close()
				}()
				_ = agent.ServeAgent(ring, c)
			}(conn)
		}
	}()

	stop := func() {
		once.Do(func() {
			mu.Lock()
			closed = true
			for c := range conns {
				_ = c.Close()
			}
			mu.Unlock()
			_ = ln.Close()
			wg.Wait()
			_ = ring.RemoveAll()
			clearRawPrivateKey(raw)
			_ = os.Remove(sockPath)
		})
	}
	return sockPath, stop, nil
}

func supportedFleetPrivateKey(raw any) bool {
	switch raw.(type) {
	case *ed25519.PrivateKey, ed25519.PrivateKey, *ecdsa.PrivateKey, *rsa.PrivateKey:
		return true
	default:
		return false
	}
}

func clearRawPrivateKey(raw any) {
	switch k := raw.(type) {
	case *ed25519.PrivateKey:
		if k != nil {
			clear(*k)
		}
	case ed25519.PrivateKey:
		clear(k)
	case *ecdsa.PrivateKey:
		if k != nil {
			clearBigInt(k.D) //nolint:staticcheck // SA1019: crypto/ecdsa has no non-deprecated in-place scalar zeroizer
		}
	case *rsa.PrivateKey:
		if k != nil {
			clearBigInt(k.D)
			for _, p := range k.Primes {
				clearBigInt(p)
			}
			clearBigInt(k.Precomputed.Dp)
			clearBigInt(k.Precomputed.Dq)
			clearBigInt(k.Precomputed.Qinv)
			k.Precomputed = rsa.PrecomputedValues{}
		}
	}
}

func clearBigInt(n *big.Int) {
	if n == nil {
		return
	}
	clear(n.Bits())
	n.SetInt64(0)
}

// writeKnownHostsFile writes knownHosts into privateDir at 0400 when
// non-whitespace content is present, returning the file path or "" when empty.
func writeKnownHostsFile(privateDir, knownHosts string) (string, error) {
	if strings.TrimSpace(knownHosts) == "" {
		return "", nil
	}
	body := knownHosts
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	path := filepath.Join(privateDir, fleetKnownHostsFileName)
	if err := os.WriteFile(path, []byte(body), 0o400); err != nil {
		return "", fmt.Errorf("executor: ansible: write known_hosts: %w", err)
	}
	return path, nil
}

// appendAnsibleSSHArgs enforces -o StrictHostKeyChecking=yes (stripping any
// pre-existing StrictHostKeyChecking entries because OpenSSH is first-match-wins)
// and appends -o UserKnownHostsFile=<knownHostsPath> unless caller already set
// UserKnownHostsFile in ANSIBLE_SSH_ARGS.
func appendAnsibleSSHArgs(env []string, knownHostsPath string) []string {
	prefix := ansibleSSHArgsEnv + "="
	existing := ""
	lastIdx := -1
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			existing = v
			lastIdx = i
		}
	}

	cleaned := stripSSHArgOption(existing, "StrictHostKeyChecking")
	var parts []string
	if cleaned != "" {
		parts = append(parts, cleaned)
	}
	if !hasSSHArgOption(cleaned, "UserKnownHostsFile") {
		parts = append(parts, "-o "+formatKnownHostsOption(knownHostsPath))
	}
	parts = append(parts, "-o StrictHostKeyChecking=yes")

	entry := prefix + strings.Join(parts, " ")

	out := make([]string, 0, len(env)+1)
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if i == lastIdx {
				out = append(out, entry)
			}
			continue
		}
		out = append(out, kv)
	}
	if lastIdx < 0 {
		out = append(out, entry)
	}
	return out
}

func formatKnownHostsOption(knownHostsPath string) string {
	// Quote paths with whitespace/special chars for both OpenSSH option splitting
	// and Ansible's shlex.split of ANSIBLE_SSH_ARGS.
	if !needsSSHArgQuote(knownHostsPath) {
		return "UserKnownHostsFile=" + knownHostsPath
	}
	escaped := strings.ReplaceAll(knownHostsPath, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return shlexQuoteSSHArg(`UserKnownHostsFile="` + escaped + `"`)
}

func stripSSHArgOption(args, opt string) string {
	tokens := splitSSHArgs(args)
	var kept []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if strings.EqualFold(tok, "-o") {
			if i+1 < len(tokens) {
				if sshOptionMatches(tokens[i+1], opt) {
					i++
					continue
				}
				kept = append(kept, tok, shlexQuoteSSHArg(tokens[i+1]))
				i++
				continue
			}
		} else if len(tok) > 2 && strings.EqualFold(tok[:2], "-o") && sshOptionMatches(tok[2:], opt) {
			continue
		}
		kept = append(kept, shlexQuoteSSHArg(tok))
	}
	return strings.Join(kept, " ")
}

func shlexQuoteSSHArg(s string) string {
	if s == "" {
		return "''"
	}
	if !needsSSHArgQuote(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, `'`, `'\''`) + "'"
}

func needsSSHArgQuote(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("-._/=:+@,%", r):
		default:
			return true
		}
	}
	return false
}

func hasSSHArgOption(args, opt string) bool {
	tokens := splitSSHArgs(args)
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if strings.EqualFold(tok, "-o") {
			if i+1 < len(tokens) && sshOptionMatches(tokens[i+1], opt) {
				return true
			}
			i++
			continue
		}
		if len(tok) > 2 && strings.EqualFold(tok[:2], "-o") && sshOptionMatches(tok[2:], opt) {
			return true
		}
	}
	return false
}

func sshOptionMatches(arg, opt string) bool {
	lowerArg := strings.ToLower(strings.TrimSpace(arg))
	lowerOpt := strings.ToLower(opt)
	if lowerArg == lowerOpt {
		return true
	}
	if !strings.HasPrefix(lowerArg, lowerOpt) {
		return false
	}
	sep := lowerArg[len(lowerOpt)]
	return sep == '=' || sep == ' ' || sep == '\t'
}

// splitSSHArgs tokenizes ANSIBLE_SSH_ARGS the way Ansible's shlex split does,
// keeping single/double quotes and backslash escapes from splitting paths.
func splitSSHArgs(s string) []string {
	var (
		tokens []string
		buf    strings.Builder
		quote  rune
		escape bool
		inTok  bool
	)
	flush := func() {
		if inTok {
			tokens = append(tokens, buf.String())
			buf.Reset()
			inTok = false
		}
	}
	for _, r := range s {
		switch {
		case escape:
			buf.WriteRune(r)
			escape = false
			inTok = true
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				buf.WriteRune(r)
			}
			inTok = true
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				escape = true
			default:
				buf.WriteRune(r)
			}
			inTok = true
		case r == '\\':
			escape = true
			inTok = true
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case unicode.IsSpace(r):
			flush()
		default:
			buf.WriteRune(r)
			inTok = true
		}
	}
	flush()
	return tokens
}
