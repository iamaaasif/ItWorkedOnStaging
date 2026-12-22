package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"runtime"
	"strings"
	"testing"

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
