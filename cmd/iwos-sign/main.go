// Command iwos-sign keeps the release key and signs agents with it. The key
// lives outside the repository, on the computer that builds releases:
// agents only install updates that are signed with it.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func key() (ed25519.PrivateKey, error) {
	file := os.Getenv("IWOS_RELEASE_KEY_FILE")
	if file == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		file = filepath.Join(dir, "iwos", "release.key")
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		seed := make([]byte, ed25519.SeedSize)
		_, _ = rand.Read(seed)
		b = []byte(base64.StdEncoding.EncodeToString(seed) + "\n")
		if err = os.MkdirAll(filepath.Dir(file), 0o700); err == nil {
			err = os.WriteFile(file, b, 0o600)
		}
		if err == nil {
			fmt.Fprintln(os.Stderr, "iwos-sign: made a new release key in "+file+". Keep a copy somewhere safe: agents accept updates signed with this key only.")
		}
	}
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New(file + " doesn't hold a release key")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func run(args []string) error {
	public := len(args) == 1 && args[0] == "public"
	sign := len(args) == 4 && args[0] == "sign"
	apt := len(args) == 2 && args[0] == "apt"
	sources := len(args) == 1 && args[0] == "sources"
	if !public && !sign && !apt && !sources {
		return errors.New("usage: iwos-sign public | iwos-sign sign VERSION ARCH FILE | iwos-sign sources | iwos-sign apt FOLDER")
	}
	k, err := key()
	if err != nil {
		return err
	}
	if apt {
		return aptRepo(k, args[1])
	}
	if sources {
		url := os.Getenv("IWOS_APT_URL")
		if url == "" {
			url = aptURL
		}
		s, err := aptSources(k, url)
		if err != nil {
			return err
		}
		_, err = fmt.Print(s)
		return err
	}
	if public {
		fmt.Println(base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey)))
		return nil
	}
	b, err := os.ReadFile(args[3])
	if err != nil {
		return err
	}
	h := sha256.Sum256(b)
	sig := ed25519.Sign(k, wire.ReleaseText(args[1], args[2], hex.EncodeToString(h[:])))
	return os.WriteFile(args[3]+".sig", []byte(args[1]+" "+base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "iwos-sign:", err)
		os.Exit(1)
	}
}
