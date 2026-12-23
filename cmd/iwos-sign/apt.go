package main

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/eddsa"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// An apt repository is a few small files next to the packages, so a GitHub
// release can be one: "latest/download" always leads to the newest.
const aptURL = "https://github.com/iamaaasif/ItWorkedOnStaging/releases/latest/download/"

// aptKey makes the OpenPGP key that apt wants from the release key, so there
// is only one key to keep. It is the same every time, and says nothing about
// the release key itself.
func aptKey(release ed25519.PrivateKey) (*openpgp.Entity, *packet.Config, error) {
	seed, err := hkdf.Key(sha256.New, release.Seed(), nil, "ItWorkedOnStaging apt repository", ed25519.SeedSize)
	if err != nil {
		return nil, nil, err
	}
	never := false
	born := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) // part of the key's identity: never change it
	conf := &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA, DefaultHash: crypto.SHA512, Time: func() time.Time { return born },
		NonDeterministicSignaturesViaNotation: &never}
	// The library keeps the curve to itself, so it comes from a throwaway key.
	other, err := openpgp.NewEntity("x", "", "", conf)
	if err != nil {
		return nil, nil, err
	}
	any, ok := other.PrivateKey.PrivateKey.(*eddsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("unexpected kind of key")
	}
	pub := eddsa.NewPublicKey(any.GetCurve())
	pub.X = ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	priv := eddsa.NewPrivateKey(*pub)
	priv.D = seed
	if err := eddsa.Validate(priv); err != nil {
		return nil, nil, err
	}
	pk := packet.NewEdDSAPrivateKey(born, priv)
	e := &openpgp.Entity{PrimaryKey: &pk.PublicKey, PrivateKey: pk, Identities: map[string]*openpgp.Identity{}}
	if err := e.AddUserId("ItWorkedOnStaging releases", "", "", conf); err != nil {
		return nil, nil, err
	}
	conf.Time = time.Now
	return e, conf, nil
}

// aptRepo turns a folder with packages into an apt repository.
func aptRepo(release ed25519.PrivateKey, dir string) error {
	e, conf, err := aptKey(release)
	if err != nil {
		return err
	}
	debs, _ := filepath.Glob(filepath.Join(dir, "*.deb"))
	if len(debs) == 0 {
		return errors.New("no packages in " + dir)
	}
	var list, archs strings.Builder
	for _, deb := range debs {
		control, err := exec.Command("dpkg-deb", "-f", deb).Output()
		if err != nil {
			return fmt.Errorf("dpkg-deb: %w", err)
		}
		arch, err := exec.Command("dpkg-deb", "-f", deb, "Architecture").Output()
		if err != nil {
			return fmt.Errorf("dpkg-deb: %w", err)
		}
		b, err := os.ReadFile(deb)
		if err != nil {
			return err
		}
		archs.WriteString(" " + strings.TrimSpace(string(arch)))
		fmt.Fprintf(&list, "%s\nFilename: %s\nSize: %d\nSHA256: %x\n\n", strings.TrimSpace(string(control)), filepath.Base(deb), len(b), sha256.Sum256(b))
	}
	text := fmt.Sprintf("Origin: ItWorkedOnStaging\nLabel: ItWorkedOnStaging\nArchitectures:%s\nDate: %s\nDescription: The ItWorkedOnStaging panel\nSHA256:\n %x %d Packages\n",
		archs.String(), time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 UTC"), sha256.Sum256([]byte(list.String())), list.Len())
	var signed bytes.Buffer
	w, err := clearsign.Encode(&signed, e.PrivateKey, conf)
	if err != nil {
		return err
	}
	_, err = w.Write([]byte(text))
	if err = errors.Join(err, w.Close()); err != nil {
		return err
	}
	for name, body := range map[string]string{"Packages": list.String(), "InRelease": signed.String() + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// aptSources is the file that points apt at the repository, with the key in it.
func aptSources(release ed25519.PrivateKey, url string) (string, error) {
	e, _, err := aptKey(release)
	if err != nil {
		return "", err
	}
	var key bytes.Buffer
	a, err := armor.Encode(&key, openpgp.PublicKeyType, nil)
	if err != nil {
		return "", err
	}
	if err := errors.Join(e.Serialize(a), a.Close()); err != nil {
		return "", err
	}
	var src strings.Builder
	fmt.Fprintf(&src, "# The ItWorkedOnStaging panel. Goes in /etc/apt/sources.list.d/\nTypes: deb\nURIs: %s\nSuites: /\nArchitectures: amd64 arm64\nSigned-By:\n", url)
	for l := range strings.Lines(strings.TrimSpace(key.String())) {
		if l = strings.TrimSpace(l); l == "" {
			l = "."
		}
		src.WriteString(" " + l + "\n")
	}
	return src.String(), nil
}
