package executor

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"
)

func TestStripSSHArgOptionAndSplit(t *testing.T) {
	got := appendAnsibleSSHArgs(
		[]string{ansibleSSHArgsEnv + `=-o ServerAliveInterval=15 -o StrictHostKeyChecking=no -oStrictHostKeyChecking=ask -o 'StrictHostKeyChecking no'`},
		"/var/lib/priv/known_hosts",
	)
	if len(got) != 1 {
		t.Fatalf("want 1 env entry, got %v", got)
	}
	val := strings.TrimPrefix(got[0], ansibleSSHArgsEnv+"=")
	if strings.Contains(strings.ToLower(val), "stricthostkeychecking=no") ||
		strings.Contains(strings.ToLower(val), "stricthostkeychecking=ask") ||
		strings.Contains(strings.ToLower(val), "stricthostkeychecking no") {
		t.Fatalf("conflicting StrictHostKeyChecking survived: %q", val)
	}
	if !strings.Contains(val, "-o ServerAliveInterval=15") {
		t.Errorf("unrelated SSH option dropped: %q", val)
	}
	if !strings.HasSuffix(val, "-o UserKnownHostsFile=/var/lib/priv/known_hosts -o StrictHostKeyChecking=yes") {
		t.Errorf("unexpected suffix: %q", val)
	}
}

func TestClearRawPrivateKeyZeroesAllSupportedTypes(t *testing.T) {
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clearRawPrivateKey(&edPriv)
	for i, b := range edPriv {
		if b != 0 {
			t.Fatalf("ed25519 byte %d non-zero after clear", i)
		}
	}

	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecD := ecPriv.D //nolint:staticcheck // SA1019: assert clearRawPrivateKey zeroes the underlying big.Int scalar
	clearRawPrivateKey(ecPriv)
	if ecD.Sign() != 0 {
		t.Fatal("ecdsa private scalar D non-zero after clear")
	}

	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaD := rsaPriv.D
	dp, dq, qinv := rsaPriv.Precomputed.Dp, rsaPriv.Precomputed.Dq, rsaPriv.Precomputed.Qinv
	clearRawPrivateKey(rsaPriv)
	if rsaD.Sign() != 0 {
		t.Fatal("rsa private exponent D non-zero after clear")
	}
	for i, p := range rsaPriv.Primes {
		if p.Sign() != 0 {
			t.Fatalf("rsa prime %d non-zero after clear", i)
		}
	}
	for _, x := range []struct {
		name string
		val  interface{ Sign() int }
		nilV bool
	}{
		{"Dp", dp, dp == nil},
		{"Dq", dq, dq == nil},
		{"Qinv", qinv, qinv == nil},
	} {
		if !x.nilV && x.val.Sign() != 0 {
			t.Fatalf("rsa precomputed %s non-zero after clear", x.name)
		}
	}
	if rsaPriv.Precomputed.Dp != nil || rsaPriv.Precomputed.Dq != nil || rsaPriv.Precomputed.Qinv != nil {
		t.Fatal("rsa Precomputed fields not cleared")
	}
}
