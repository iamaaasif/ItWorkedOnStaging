package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func TestContainerHashesStayClosed(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"etc/shadow": "root:hash", "etc/passwd": "root:x"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/shadow", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := &place{root: fd}
	defer p.Close()
	p.sealHashes()
	for _, name := range []string{"/etc/shadow", "/link", "/../etc/shadow"} {
		if _, err := p.read(wire.PlaceRead{Place: wire.Place{Path: name}}); !errors.Is(err, errSealed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if c, err := p.read(wire.PlaceRead{Place: wire.Place{Path: "/etc/passwd"}}); err != nil || string(c.Data) != "root:x" {
		t.Error(c, err)
	}
}
