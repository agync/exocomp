package executor_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"exocomp.dev/exocomp/internal/executor"
)

func generateTestClientSSHKey(t *testing.T) (pemBytes []byte, pub ssh.PublicKey) {
	t.Helper()
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(edPriv, "exocomp-fleet-test")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(edPub)
	if err != nil {
		t.Fatalf("client public key: %v", err)
	}
	return pem.EncodeToMemory(block), sshPub
}

func generateTestHostSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	return signer
}

func formatTestKnownHost(port int, pub ssh.PublicKey) string {
	return fmt.Sprintf("[127.0.0.1]:%d %s %s\n",
		port, pub.Type(), base64.StdEncoding.EncodeToString(pub.Marshal()))
}

func startTestSSHServer(t *testing.T, authorizedPub ssh.PublicKey) (port int, knownHostLine string) {
	t.Helper()
	hostSigner := generateTestHostSigner(t)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if authorizedPub != nil && bytes.Equal(key.Marshal(), authorizedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized public key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh server: %v", err)
	}
	port = ln.Addr().(*net.TCPAddr).Port
	knownHostLine = formatTestKnownHost(port, hostSigner.PublicKey())

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		conns  = map[net.Conn]struct{}{}
		closed bool
	)
	t.Cleanup(func() {
		mu.Lock()
		closed = true
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		_ = ln.Close()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = rawConn.Close()
				return
			}
			conns[rawConn] = struct{}{}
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

				sConn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer func() { _ = sConn.Close() }()
				go ssh.DiscardRequests(reqs)

				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unknown channel type")
						continue
					}
					ch, creqs, err := newChan.Accept()
					if err != nil {
						return
					}
					wg.Add(1)
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						defer wg.Done()
						defer func() { _ = ch.Close() }()
						for req := range creqs {
							if req.Type == "exec" {
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								_, _ = ch.Write([]byte("ssh-auth-ok\n"))
								var status [4]byte
								binary.BigEndian.PutUint32(status[:], 0)
								_, _ = ch.SendRequest("exit-status", false, status[:])
								return
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}(ch, creqs)
				}
			}(rawConn)
		}
	}()

	return port, knownHostLine
}

func requireSSHClient(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh not installed: %v", err)
	}
}

// TestAnsibleFleetSSHAgentAndKnownHosts proves the per-job in-memory ssh-agent
// and known_hosts enforcement end to end against a real in-process ssh server
// and the OpenSSH client binary.
func TestAnsibleFleetSSHAgentAndKnownHosts(t *testing.T) {
	requireSSHClient(t)

	clientPEM, clientPub := generateTestClientSSHKey(t)
	port, knownLine := startTestSSHServer(t, clientPub)

	// Extract a middle non-header base64 slice of the private key so tests can
	// verify zero private key material ever lands in job events or on disk.
	pemLines := strings.Split(strings.TrimSpace(string(clientPEM)), "\n")
	if len(pemLines) < 4 {
		t.Fatalf("unexpected PEM line count: %d", len(pemLines))
	}
	keyBodyFragment := pemLines[2]

	sshWrapperScript := fmt.Sprintf(`
for a in "$@"; do
  echo "ARGV:$a"
done
echo "SSH_AUTH_SOCK=${SSH_AUTH_SOCK:-}"
echo "ANSIBLE_SSH_ARGS=${ANSIBLE_SSH_ARGS:-}"
if [ -n "${SSH_AUTH_SOCK:-}" ]; then
  priv_dir=$(dirname "$SSH_AUTH_SOCK")
  echo "SOCK_MODE=$(stat -c '%%a' "$SSH_AUTH_SOCK")"
  for f in "$priv_dir"/*; do
    [ -e "$f" ] || continue
    echo "PRIV_ENTRY:$(basename "$f"):$(stat -c '%%a' "$f")"
    if [ -f "$f" ] && grep -q "PRIVATE KEY" "$f"; then
      echo "LEAKED_KEY_FILE:$f" >&2
      exit 99
    fi
  done
fi
exec ssh -F /dev/null -o GlobalKnownHostsFile=/dev/null -o IdentityFile=none \
  -o BatchMode=yes -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no \
  $ANSIBLE_SSH_ARGS -p %d -l fleet 127.0.0.1 true
`, port)

	t.Run("authenticates via SSH_AUTH_SOCK without key files on disk and cleans up", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		privRoot := shortPrivateRoot(t)
		bin := fakeAnsible(t, sshWrapperScript)
		keyCopy := bytes.Clone(clientPEM)

		res, sink := runAnsible(t, executor.AnsibleOptions{
			Binary:         bin,
			PrivateDirRoot: privRoot,
			FleetSSHKey:    keyCopy,
			KnownHosts:     knownLine,
		}, executor.AnsibleArgv("/p/site.yml", ""))

		allOut := strings.Join(sink.msgs(""), "\n")
		if res.ExitCode != 0 {
			t.Fatalf("exit code = %d, want 0:\n%s", res.ExitCode, allOut)
		}
		if !strings.Contains(allOut, "ssh-auth-ok") {
			t.Errorf("ssh did not authenticate against server:\n%s", allOut)
		}
		if !strings.Contains(allOut, "SOCK_MODE=600") {
			t.Errorf("a.sock mode not 600:\n%s", allOut)
		}
		if !strings.Contains(allOut, "PRIV_ENTRY:known_hosts:400") {
			t.Errorf("known_hosts not written at mode 400:\n%s", allOut)
		}
		if strings.Contains(allOut, "--ssh-identity") {
			t.Errorf("unexpected --ssh-identity flag in argv:\n%s", allOut)
		}
		if !strings.Contains(allOut, "-o UserKnownHostsFile=") || !strings.Contains(allOut, "-o StrictHostKeyChecking=yes") {
			t.Errorf("ANSIBLE_SSH_ARGS missing strict known_hosts flags:\n%s", allOut)
		}

		// Zero private key bytes in any emitted event.
		for _, ev := range sink.events {
			if strings.Contains(ev.Msg, "PRIVATE KEY") || strings.Contains(ev.Msg, keyBodyFragment) ||
				strings.Contains(ev.RawJSON, "PRIVATE KEY") || strings.Contains(ev.RawJSON, keyBodyFragment) {
				t.Fatalf("private key material leaked into event: %+v", ev)
			}
		}

		// Caller's slice remains intact (internal clone was zeroed).
		if !bytes.Equal(keyCopy, clientPEM) {
			t.Errorf("caller FleetSSHKey slice was mutated")
		}

		// a.sock, known_hosts, and private dir are cleaned up when Run finishes.
		left, err := os.ReadDir(privRoot)
		if err != nil {
			t.Fatalf("read private root: %v", err)
		}
		if len(left) != 0 {
			t.Errorf("private directory survived Run: %v", left)
		}
	})

	t.Run("mismatched host key in known_hosts fails closed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		privRoot := shortPrivateRoot(t)
		bin := fakeAnsible(t, sshWrapperScript)
		wrongSigner := generateTestHostSigner(t)
		wrongKnown := formatTestKnownHost(port, wrongSigner.PublicKey())

		res, sink := runAnsible(t, executor.AnsibleOptions{
			Binary:         bin,
			PrivateDirRoot: privRoot,
			FleetSSHKey:    clientPEM,
			KnownHosts:     wrongKnown,
		}, executor.AnsibleArgv("/p/site.yml", ""))

		allOut := strings.Join(sink.msgs(""), "\n")
		if res.ExitCode == 0 {
			t.Fatalf("mismatched known_hosts succeeded unexpectedly:\n%s", allOut)
		}
		if !strings.Contains(allOut, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
			t.Errorf("expected REMOTE HOST IDENTIFICATION HAS CHANGED from pinned mismatch, got:\n%s", allOut)
		}
		if !strings.Contains(allOut, "known_hosts:1") {
			t.Errorf("expected offending key reference in per-job known_hosts, got:\n%s", allOut)
		}

		left, err := os.ReadDir(privRoot)
		if err != nil {
			t.Fatalf("read private root: %v", err)
		}
		if len(left) != 0 {
			t.Errorf("private directory survived failed run: %v", left)
		}
	})

	t.Run("setting spec.SSHIdentityFiles skips FleetSSHKey injection", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		privRoot := shortPrivateRoot(t)
		bin := fakeAnsible(t, sshWrapperScript)
		customID := filepath.Join(t.TempDir(), "custom_id")
		if err := os.WriteFile(customID, []byte("unused"), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var sink collector
		res, err := executor.NewAnsible(executor.AnsibleOptions{
			Binary:         bin,
			PrivateDirRoot: privRoot,
			FleetSSHKey:    clientPEM,
			KnownHosts:     knownLine,
		}).Run(ctx, executor.Spec{
			Kind:             executor.KindAnsible,
			Argv:             executor.AnsibleArgv("/p/site.yml", ""),
			SSHIdentityFiles: []string{customID},
		}, &sink)
		if err != nil {
			t.Fatalf("run: %v", err)
		}

		allOut := strings.Join(sink.msgs(""), "\n")
		// Because SSH_AUTH_SOCK was NOT injected, ssh without -i cannot use the fleet key and exits non-zero.
		if res.ExitCode == 0 {
			t.Fatalf("ssh succeeded despite spec.SSHIdentityFiles suppressing FleetSSHKey:\n%s", allOut)
		}
		if !slices.Contains(sink.msgs(executor.LevelInfo), "SSH_AUTH_SOCK=") {
			t.Errorf("SSH_AUTH_SOCK was injected even though spec.SSHIdentityFiles was set:\n%s", allOut)
		}
		if !strings.Contains(allOut, "-o UserKnownHostsFile=") || !strings.Contains(allOut, "-o StrictHostKeyChecking=yes") {
			t.Errorf("known_hosts pinning missing when SSHIdentityFiles set:\n%s", allOut)
		}
	})

	t.Run("preserves existing ANSIBLE_SSH_ARGS and respects caller UserKnownHostsFile", func(t *testing.T) {
		cases := []struct {
			name        string
			parentArgs  string
			explicitArg string
			wantPrefix  string
			wantCustom  bool
		}{
			{
				name:        "appends to explicit ANSIBLE_SSH_ARGS without UserKnownHostsFile",
				explicitArg: "-o ServerAliveInterval=15",
				wantPrefix:  "ANSIBLE_SSH_ARGS=-o ServerAliveInterval=15 -o UserKnownHostsFile=",
			},
			{
				name:       "appends to parent ANSIBLE_SSH_ARGS without UserKnownHostsFile",
				parentArgs: "-o Compression=yes",
				wantPrefix: "ANSIBLE_SSH_ARGS=-o Compression=yes -o UserKnownHostsFile=",
			},
			{
				name:        "skips UserKnownHostsFile when caller already set it",
				explicitArg: "-o ServerAliveInterval=15 -o UserKnownHostsFile=/custom/kh",
				wantPrefix:  "ANSIBLE_SSH_ARGS=-o ServerAliveInterval=15 -o UserKnownHostsFile=/custom/kh -o StrictHostKeyChecking=yes",
				wantCustom:  true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.parentArgs != "" {
					t.Setenv("ANSIBLE_SSH_ARGS", tc.parentArgs)
				} else {
					t.Setenv("ANSIBLE_SSH_ARGS", "")
				}
				bin := fakeAnsible(t, `env | grep '^ANSIBLE_SSH_ARGS=' || true`)
				var env []string
				if tc.explicitArg != "" {
					env = []string{"ANSIBLE_SSH_ARGS=" + tc.explicitArg}
				}
				res, sink := runAnsible(t, executor.AnsibleOptions{
					Binary:         bin,
					PrivateDirRoot: shortPrivateRoot(t),
					Env:            env,
					KnownHosts:     knownLine,
				}, executor.AnsibleArgv("/p/site.yml", ""))
				if res.ExitCode != 0 {
					t.Fatalf("exit code = %d", res.ExitCode)
				}
				lines := sink.msgs(executor.LevelInfo)
				var sshArgsLines []string
				for _, l := range lines {
					if strings.HasPrefix(l, "ANSIBLE_SSH_ARGS=") {
						sshArgsLines = append(sshArgsLines, l)
					}
				}
				if len(sshArgsLines) != 1 {
					t.Fatalf("want exactly 1 ANSIBLE_SSH_ARGS entry, got %q", sshArgsLines)
				}
				got := sshArgsLines[0]
				if !strings.HasPrefix(got, tc.wantPrefix) {
					t.Errorf("ANSIBLE_SSH_ARGS = %q, want prefix %q", got, tc.wantPrefix)
				}
				if !strings.HasSuffix(got, "-o StrictHostKeyChecking=yes") {
					t.Errorf("ANSIBLE_SSH_ARGS = %q, want suffix -o StrictHostKeyChecking=yes", got)
				}
				if tc.wantCustom && strings.Count(got, "UserKnownHostsFile") != 1 {
					t.Errorf("UserKnownHostsFile appended twice: %q", got)
				}
			})
		}
	})

	t.Run("rejects AF_UNIX socket path >= 108 bytes cleanly", func(t *testing.T) {
		deep := filepath.Join(t.TempDir(), strings.Repeat("a", 85))
		if err := os.MkdirAll(deep, 0o700); err != nil {
			t.Fatal(err)
		}
		var sink collector
		_, err := executor.NewAnsible(executor.AnsibleOptions{
			Binary:         fakeAnsible(t, "exit 0\n"),
			PrivateDirRoot: deep,
			FleetSSHKey:    clientPEM,
		}).Run(context.Background(), executor.Spec{
			Kind: executor.KindAnsible,
			Argv: executor.AnsibleArgv("/p/site.yml", ""),
		}, &sink)
		if err == nil {
			t.Fatal("expected error for >=108-byte AF_UNIX socket path, got nil")
		}
		if !strings.Contains(err.Error(), "108") && !strings.Contains(err.Error(), "AF_UNIX") {
			t.Errorf("error %q should mention AF_UNIX / 108-byte limit", err)
		}
		left, err := os.ReadDir(deep)
		if err != nil {
			t.Fatalf("read deep dir: %v", err)
		}
		if len(left) != 0 {
			t.Errorf("private dir leaked after socket path error: %v", left)
		}
	})

	t.Run("sandboxed ansible permits AF_UNIX connect to a.sock inside private", func(t *testing.T) {
		if testing.Short() {
			t.Skip("requires real nono sandbox")
		}
		requireNono(t)

		data := sandboxDataDir(t)
		privRoot := shortPrivateRoot(t)
		workDir := t.TempDir()
		bin := fakeAnsible(t, sshWrapperScript)

		// Grant the directory holding ssh plus workDir (and fakeAnsible's dir is
		// granted automatically via ToolGrants(Binary)).
		sbOpts := executor.SandboxOptions{
			DataDir:   data,
			ReadPaths: executor.ToolGrants("ssh"),
		}
		drv := executor.NewSandboxedAnsible(executor.AnsibleOptions{
			Binary:         bin,
			PrivateDirRoot: privRoot,
			FleetSSHKey:    clientPEM,
			KnownHosts:     knownLine,
		}, sbOpts)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		var sink collector
		res, err := drv.Run(ctx, executor.Spec{
			Kind:        executor.KindAnsible,
			Argv:        executor.AnsibleArgv("/p/site.yml", ""),
			Dir:         workDir,
			EgressPorts: []int{port},
		}, &sink)
		if err != nil {
			t.Fatalf("sandboxed run: %v", err)
		}
		allOut := strings.Join(sink.msgs(""), "\n")
		if res.ExitCode != 0 {
			t.Fatalf("sandboxed ansible ssh run exited %d (port %d):\n%s",
				res.ExitCode, port, allOut)
		}
		if !strings.Contains(allOut, "ssh-auth-ok") {
			t.Errorf("sandboxed ssh did not authenticate via a.sock:\n%s", allOut)
		}
		if !strings.Contains(allOut, "SOCK_MODE=600") {
			t.Errorf("a.sock mode not 600 under sandbox:\n%s", allOut)
		}
		_ = strconv.Itoa(port)
	})

	t.Run("rejects invalid FleetSSHKey PEM and ignores whitespace-only KnownHosts", func(t *testing.T) {
		t.Setenv("ANSIBLE_SSH_ARGS", "")
		privRoot := shortPrivateRoot(t)
		var sink collector
		_, err := executor.NewAnsible(executor.AnsibleOptions{
			Binary:         fakeAnsible(t, "exit 0\n"),
			PrivateDirRoot: privRoot,
			FleetSSHKey:    []byte("not-a-valid-private-key"),
		}).Run(context.Background(), executor.Spec{
			Kind: executor.KindAnsible,
			Argv: executor.AnsibleArgv("/p/site.yml", ""),
		}, &sink)
		if err == nil {
			t.Fatal("expected parse error for invalid FleetSSHKey, got nil")
		}
		if left, rerr := os.ReadDir(privRoot); rerr != nil || len(left) != 0 {
			t.Errorf("private dir not cleaned up after key parse error: %v (err=%v)", left, rerr)
		}

		res, wsSink := runAnsible(t, executor.AnsibleOptions{
			Binary:         fakeAnsible(t, `env | grep '^ANSIBLE_SSH_ARGS=' || true`),
			PrivateDirRoot: privRoot,
			KnownHosts:     "   \n\t  ",
		}, executor.AnsibleArgv("/p/site.yml", ""))
		if res.ExitCode != 0 {
			t.Fatalf("exit code = %d", res.ExitCode)
		}
		for _, l := range wsSink.msgs(executor.LevelInfo) {
			if strings.HasPrefix(l, "ANSIBLE_SSH_ARGS=") && strings.TrimPrefix(l, "ANSIBLE_SSH_ARGS=") != "" {
				t.Errorf("whitespace-only KnownHosts injected ANSIBLE_SSH_ARGS: %q", l)
			}
		}
	})

	t.Run("strips inherited StrictHostKeyChecking=no and fails closed on mismatch", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		privRoot := shortPrivateRoot(t)
		wrongSigner := generateTestHostSigner(t)
		wrongKnown := formatTestKnownHost(port, wrongSigner.PublicKey())

		// Fake ansible runs ssh with eval so shell quoting from ANSIBLE_SSH_ARGS applies.
		evalScript := fmt.Sprintf(`
eval "set -- $ANSIBLE_SSH_ARGS"
echo "ANSIBLE_SSH_ARGS=$ANSIBLE_SSH_ARGS"
exec ssh -F /dev/null -o GlobalKnownHostsFile=/dev/null -o IdentityFile=none \
  -o BatchMode=yes -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no \
  "$@" -p %d -l fleet 127.0.0.1 true
`, port)
		bin := fakeAnsible(t, evalScript)

		for _, inherited := range []string{
			"-o StrictHostKeyChecking=no -o ServerAliveInterval=15",
			"-oStrictHostKeyChecking=no",
		} {
			t.Setenv("ANSIBLE_SSH_ARGS", inherited)
			res, sink := runAnsible(t, executor.AnsibleOptions{
				Binary:         bin,
				PrivateDirRoot: privRoot,
				FleetSSHKey:    clientPEM,
				KnownHosts:     wrongKnown,
			}, executor.AnsibleArgv("/p/site.yml", ""))
			allOut := strings.Join(sink.msgs(""), "\n")
			if res.ExitCode == 0 {
				t.Fatalf("inherited %q bypassed host key check:\n%s", inherited, allOut)
			}
			if !strings.Contains(allOut, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
				t.Errorf("inherited %q did not fail with pinned host key mismatch:\n%s", inherited, allOut)
			}
			if strings.Contains(allOut, "StrictHostKeyChecking=no") {
				t.Errorf("conflicting StrictHostKeyChecking=no survived in ANSIBLE_SSH_ARGS:\n%s", allOut)
			}
		}
	})

	t.Run("quotes UserKnownHostsFile when PrivateDirRoot contains spaces", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ANSIBLE_SSH_ARGS", "")
		baseShort := shortPrivateRoot(t)
		spacedRoot := filepath.Join(baseShort, "with space")
		if err := os.MkdirAll(spacedRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		evalScript := fmt.Sprintf(`
eval "set -- $ANSIBLE_SSH_ARGS"
exec ssh -F /dev/null -o GlobalKnownHostsFile=/dev/null -o IdentityFile=none \
  -o BatchMode=yes -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no \
  "$@" -p %d -l fleet 127.0.0.1 true
`, port)
		res, sink := runAnsible(t, executor.AnsibleOptions{
			Binary:         fakeAnsible(t, evalScript),
			PrivateDirRoot: spacedRoot,
			FleetSSHKey:    clientPEM,
			KnownHosts:     knownLine,
		}, executor.AnsibleArgv("/p/site.yml", ""))
		allOut := strings.Join(sink.msgs(""), "\n")
		if res.ExitCode != 0 {
			t.Fatalf("spaced PrivateDirRoot ssh failed (exit %d):\n%s", res.ExitCode, allOut)
		}
		if !strings.Contains(allOut, "ssh-auth-ok") {
			t.Errorf("spaced PrivateDirRoot did not authenticate:\n%s", allOut)
		}
	})
}
