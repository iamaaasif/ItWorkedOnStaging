package main

import (
	"bytes"
	"crypto/ed25519"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
)

// Servers keep the public half for years, so the same release key has to give
// the same apt key in every version of this program.
func TestAptKeyStays(t *testing.T) {
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	e, conf, err := aptKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := e.PrimaryKey.KeyIdString(), "40FE34B31995E474"; got != want {
		t.Fatalf("the apt key changed: %s, not %s", got, want)
	}
	other, _, _ := aptKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, ed25519.SeedSize)))
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, e.PrivateKey, conf)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("hello\n"))
	_ = w.Close()
	b, _ := clearsign.Decode(out.Bytes())
	if _, err := b.VerifySignature(openpgp.EntityList{e}, nil); err != nil {
		t.Fatal(err)
	}
	b, _ = clearsign.Decode(out.Bytes())
	if _, err := b.VerifySignature(openpgp.EntityList{other}, nil); err == nil {
		t.Fatal("another key passes")
	}
}
