package main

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
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"exocomp.dev/exocomp/internal/executor"
	"exocomp.dev/exocomp/internal/queue"
	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/store"
)

func startFleetTestSSHServer(t *testing.T, authorizedPub ssh.PublicKey) (int, store.KnownHost) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), authorizedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized public key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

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

				sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer func() { _ = sc.Close() }()
				go ssh.DiscardRequests(reqs)

				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unknown channel")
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
								_, _ = ch.Write([]byte("fleet-ssh-verified\n"))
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

	pub := hostSigner.PublicKey()
	return port, store.KnownHost{
		Host:    fmt.Sprintf("[127.0.0.1]:%d", port),
		KeyType: pub.Type(),
		Key:     base64.StdEncoding.EncodeToString(pub.Marshal()),
	}
}

// TestFleetSSHKeyAndKnownHostsWiredInJobDriver proves ansibleJobDriver unseals
// fleet/ssh into the per-job agent, loads recorded known_hosts into
// ANSIBLE_SSH_ARGS, scrubs any emitted key bytes via the redactor, and skips
// fleet/ssh when spec.SSHIdentityFiles is set.
func TestFleetSSHKeyAndKnownHostsWiredInJobDriver(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh not installed: %v", err)
	}
	forceDisabledTier(t)
	dir := initForSource(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(edPriv, "exocomp-fleet")
	if err != nil {
		t.Fatal(err)
	}
	clientPEM := pem.EncodeToMemory(block)
	clientSSHPub, err := ssh.NewPublicKey(edPub)
	if err != nil {
		t.Fatal(err)
	}

	port, kh := startFleetTestSSHServer(t, clientSSHPub)

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	env, err := secrets.Open(dir)
	if err != nil {
		t.Fatalf("open envelope: %v", err)
	}
	defer func() { _ = env.Close() }()

	sealed, err := env.Seal(fleetKeySecret, fleetKeyKind, clientPEM)
	if err != nil {
		t.Fatalf("seal fleet key: %v", err)
	}
	if _, err := st.CreateSecret(ctx, store.SecretRow{
		Name: sealed.Name, Kind: sealed.Kind,
		Nonce: sealed.Nonce, Ciphertext: sealed.Ciphertext,
		AAD: sealed.Name + "|" + sealed.Kind,
	}); err != nil {
		t.Fatalf("store fleet key: %v", err)
	}
	if err := st.RecordKnownHost(ctx, kh); err != nil {
		t.Fatalf("record known host: %v", err)
	}

	// Write a PEM probe file that the fake ansible-playbook echoes to prove
	// ansibleJobDriver added the unsealed fleet/ssh bytes to the redactor.
	pemSentinelPath := filepath.Join(t.TempDir(), "sentinel.pem")
	if err := os.WriteFile(pemSentinelPath, clientPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	sockRecordPath := filepath.Join(t.TempDir(), "sock.path")
	home := t.TempDir()
	t.Setenv("HOME", home)

	binDir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s' "${SSH_AUTH_SOCK:-}" > %q
echo "DUMP_PEM_START"
cat %q
echo "DUMP_PEM_END"
exec ssh -F /dev/null -o GlobalKnownHostsFile=/dev/null -o IdentityFile=none \
  -o BatchMode=yes -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no \
  $ANSIBLE_SSH_ARGS -p %d -l fleet 127.0.0.1 true
`, sockRecordPath, pemSentinelPath, port)
	if err := os.WriteFile(filepath.Join(binDir, executor.AnsibleBinary), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	drv := ansibleJobDriver{store: st, env: env, dataDir: dir}
	q := queue.New(st, drv, queue.Options{Workers: 1, PollInterval: 20 * time.Millisecond})

	job, err := q.Enqueue(ctx, queue.Spec{
		Runbook: "playbook",
		Kind:    executor.KindAnsible,
		Trigger: "manual",
		Argv:    executor.AnsibleArgv("/repo/site.yml", ""),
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
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded:\n%s", final.State, jobEventText(t, job.ID))
	}

	sockUsed, err := os.ReadFile(sockRecordPath)
	if err != nil {
		t.Fatalf("read recorded sock path: %v", err)
	}
	if len(strings.TrimSpace(string(sockUsed))) == 0 {
		t.Fatal("SSH_AUTH_SOCK was empty inside job")
	}
	if _, err := os.Stat(string(sockUsed)); !os.IsNotExist(err) {
		t.Errorf("agent socket survived job completion: stat err = %v", err)
	}

	events := jobEventText(t, job.ID)
	if !strings.Contains(events, "fleet-ssh-verified") {
		t.Errorf("job events missing ssh server output:\n%s", events)
	}
	if !strings.Contains(events, secrets.Marker) {
		t.Errorf("redactor did not scrub fleet/ssh key material:\n%s", events)
	}
	pemLines := strings.Split(strings.TrimSpace(string(clientPEM)), "\n")
	for _, line := range pemLines {
		if len(line) >= 12 && strings.Contains(events, line) {
			t.Errorf("unredacted fleet SSH key line %q leaked into events:\n%s", line, events)
		}
	}
}

// TestFleetSSHAbsentSoloHomelabNoOp verifies that a zero-ceremony solo homelab
// with no fleet/ssh secret and no known_hosts entries runs ansible jobs with no
// SSH_AUTH_SOCK and no ANSIBLE_SSH_ARGS injected.
func TestFleetSSHAbsentSoloHomelabNoOp(t *testing.T) {
	forceDisabledTier(t)
	dir := initForSource(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	env, err := secrets.Open(dir)
	if err != nil {
		t.Fatalf("open envelope: %v", err)
	}
	defer func() { _ = env.Close() }()

	probe := filepath.Join(t.TempDir(), "env.txt")
	binDir := t.TempDir()
	script := "#!/bin/sh\nenv > " + probe + "\n"
	if err := os.WriteFile(filepath.Join(binDir, executor.AnsibleBinary), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANSIBLE_SSH_ARGS", "")

	drv := ansibleJobDriver{store: st, env: env, dataDir: dir}
	q := queue.New(st, drv, queue.Options{Workers: 1, PollInterval: 20 * time.Millisecond})
	job, err := q.Enqueue(ctx, queue.Spec{
		Runbook: "playbook",
		Kind:    executor.KindAnsible,
		Trigger: "manual",
		Argv:    executor.AnsibleArgv("/repo/site.yml", ""),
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
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded", final.State)
	}
	gotEnv, err := os.ReadFile(probe)
	if err != nil {
		t.Fatalf("read probe env: %v", err)
	}
	if strings.Contains(string(gotEnv), "SSH_AUTH_SOCK=") {
		t.Errorf("solo homelab run without fleet/ssh received SSH_AUTH_SOCK:\n%s", gotEnv)
	}
	for _, line := range strings.Split(string(gotEnv), "\n") {
		if v, ok := strings.CutPrefix(line, "ANSIBLE_SSH_ARGS="); ok && v != "" {
			t.Errorf("solo homelab run without known_hosts received non-empty ANSIBLE_SSH_ARGS=%q", v)
		}
	}
}

// TestFleetSSHIsolationWithSSHIdentityFiles proves that a job declaring its own
// --ssh-identity key never receives SSH_AUTH_SOCK for fleet/ssh even when
// fleet/ssh is sealed, while still receiving recorded known_hosts pins.
func TestFleetSSHIsolationWithSSHIdentityFiles(t *testing.T) {
	forceDisabledTier(t)
	dir := initForSource(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(edPriv, "exocomp-fleet")
	if err != nil {
		t.Fatal(err)
	}
	clientPEM := pem.EncodeToMemory(block)

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	env, err := secrets.Open(dir)
	if err != nil {
		t.Fatalf("open envelope: %v", err)
	}
	defer func() { _ = env.Close() }()

	sealed, err := env.Seal(fleetKeySecret, fleetKeyKind, clientPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSecret(ctx, store.SecretRow{
		Name: sealed.Name, Kind: sealed.Kind,
		Nonce: sealed.Nonce, Ciphertext: sealed.Ciphertext,
		AAD: sealed.Name + "|" + sealed.Kind,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordKnownHost(ctx, store.KnownHost{
		Host: "node0", KeyType: "ssh-ed25519", Key: "AAAAtest",
	}); err != nil {
		t.Fatal(err)
	}

	idFile := filepath.Join(t.TempDir(), "custom_id")
	if err := os.WriteFile(idFile, []byte("unused"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := filepath.Join(t.TempDir(), "env.txt")
	binDir := t.TempDir()
	script := "#!/bin/sh\nenv > " + probe + "\n"
	if err := os.WriteFile(filepath.Join(binDir, executor.AnsibleBinary), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANSIBLE_SSH_ARGS", "")

	drv := ansibleJobDriver{store: st, env: env, dataDir: dir}
	q := queue.New(st, drv, queue.Options{Workers: 1, PollInterval: 20 * time.Millisecond})
	job, err := q.Enqueue(ctx, queue.Spec{
		Runbook:          "playbook",
		Kind:             executor.KindAnsible,
		Trigger:          "manual",
		Argv:             executor.AnsibleArgv("/repo/site.yml", ""),
		SSHIdentityFiles: []string{idFile},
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
	if final.State != store.StateSucceeded {
		t.Fatalf("job state = %s, want succeeded", final.State)
	}
	gotEnv, err := os.ReadFile(probe)
	if err != nil {
		t.Fatalf("read probe env: %v", err)
	}
	if strings.Contains(string(gotEnv), "SSH_AUTH_SOCK=") {
		t.Errorf("SSH_AUTH_SOCK leaked when SSHIdentityFiles set:\n%s", gotEnv)
	}
	if !strings.Contains(string(gotEnv), "ANSIBLE_SSH_ARGS=-o UserKnownHostsFile=") {
		t.Errorf("ANSIBLE_SSH_ARGS missing known_hosts pin:\n%s", gotEnv)
	}
}

// TestFleetSSHRefusesWrongKindRow proves ansibleJobDriver refuses a secret
// planted under fleet/ssh with a kind other than fleet-ssh-key.
func TestFleetSSHRefusesWrongKindRow(t *testing.T) {
	forceDisabledTier(t)
	dir := initForSource(t)
	ctx := context.Background()

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	env, err := secrets.Open(dir)
	if err != nil {
		t.Fatalf("open envelope: %v", err)
	}
	defer func() { _ = env.Close() }()

	sealed, err := env.Seal(fleetKeySecret, "generic", []byte("not-a-fleet-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSecret(ctx, store.SecretRow{
		Name: sealed.Name, Kind: sealed.Kind,
		Nonce: sealed.Nonce, Ciphertext: sealed.Ciphertext,
		AAD: sealed.Name + "|" + sealed.Kind,
	}); err != nil {
		t.Fatal(err)
	}

	job, err := st.CreateJob(ctx, store.NewJob{
		Runbook: "/repo/site.yml",
		Kind:    executor.KindAnsible,
		Trigger: "manual",
	})
	if err != nil {
		t.Fatal(err)
	}

	drv := ansibleJobDriver{store: st, env: env, dataDir: dir}
	_, err = drv.Run(ctx, executor.Spec{
		JobID: job.ID,
		Kind:  executor.KindAnsible,
		Argv:  executor.AnsibleArgv("/repo/site.yml", ""),
	}, discardJobSink{})
	if err == nil {
		t.Fatal("expected error for wrong-kind fleet/ssh row, got nil")
	}
	if !strings.Contains(err.Error(), fleetKeySecret) || !strings.Contains(err.Error(), "generic") {
		t.Fatalf("expected fleet/ssh wrong-kind error, got: %v", err)
	}
}

type discardJobSink struct{}

func (discardJobSink) Emit(executor.Event) {}
