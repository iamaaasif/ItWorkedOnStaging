package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/pki"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// An update must be signed for exactly this version, processor and program.
// The unsigned ones have to fail before anything is downloaded.
func TestUpdatesMustBeSigned(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	sum := strings.Repeat("ab", 32)
	sign := func(k ed25519.PrivateKey, version, arch, sum string) wire.AgentUpdate {
		return wire.AgentUpdate{SHA256: sum, Version: "v2", Sig: ed25519.Sign(k, wire.ReleaseText(version, arch, sum))}
	}
	a := New("v1")
	if err := a.update(context.Background(), sign(key, "v2", runtime.GOARCH, sum)); err == nil || !strings.Contains(err.Error(), "without a release key") {
		t.Fatal(err)
	}
	a.ReleaseKey = base64.StdEncoding.EncodeToString(pub)
	changed := sign(key, "v2", runtime.GOARCH, sum)
	changed.SHA256 = strings.Repeat("cd", 32)
	for name, u := range map[string]wire.AgentUpdate{
		"no signature": {SHA256: sum, Version: "v2"}, "another key": sign(other, "v2", runtime.GOARCH, sum), "another version": sign(key, "v3", runtime.GOARCH, sum),
		"another processor": sign(key, "v2", "riscv", sum), "another program": changed,
	} {
		if err := a.update(context.Background(), u); err == nil || !strings.Contains(err.Error(), "isn't signed") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAgentsOnlyGoForward(t *testing.T) {
	for _, v := range []struct {
		next, now string
		older     bool
	}{{"1.0.5", "1.0.6", true}, {"v1.0.9", "1.0.10", true}, {"1.9.9", "2.0.0", true}, {"1.0.6", "1.0.6", false}, {"1.1.0", "1.0.6", false}, {"v1.0.6-2-gabc", "1.0.6", false}, {"dev", "1.0.6", false}, {"1.0.5", "dev", false}} {
		if older(v.next, v.now) != v.older {
			t.Errorf("%s over %s", v.next, v.now)
		}
	}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	a, sum := New("1.0.6"), strings.Repeat("ab", 32)
	a.ReleaseKey = base64.StdEncoding.EncodeToString(pub)
	u := wire.AgentUpdate{SHA256: sum, Version: "1.0.5", Sig: ed25519.Sign(key, wire.ReleaseText("1.0.5", runtime.GOARCH, sum))}
	if err := a.update(context.Background(), u); err == nil || !strings.Contains(err.Error(), "only go forward") {
		t.Fatal(err)
	}
}

func TestCertificateWithItsKey(t *testing.T) {
	ca, err := pki.Open(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	a := New("1.0.6")
	a.StateDir = t.TempDir()
	put := func(name string, parts ...[]byte) {
		if err := os.WriteFile(a.file(name), bytes.Join(parts, nil), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pair := func() (key, cert []byte) {
		key, csr, err := pki.NewAgentKey()
		if err != nil {
			t.Fatal(err)
		}
		cert, _, err = ca.SignAgent(csr, "srv_x")
		if err != nil {
			t.Fatal(err)
		}
		return key, cert
	}
	put("ca.crt", ca.CertPEM())
	key, cert := pair()
	put("agent.key", key)
	put("agent.crt", cert)
	if _, _, err := a.tlsConfig(); err != nil {
		t.Fatal(err)
	}
	// Renewed, and the power went before the second file was written.
	next, renewed := pair()
	put("agent.crt", renewed, next)
	if _, _, err := a.tlsConfig(); err != nil {
		t.Fatal(err)
	}
}
