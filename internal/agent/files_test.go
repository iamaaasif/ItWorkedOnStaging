package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func testApp(t *testing.T) (*Agent, string) {
	t.Helper()
	d := t.TempDir()
	a := New("test")
	a.StateDir, a.AppsDir, a.TrashDir = d+"/state", d+"/apps", d+"/trash"
	root := filepath.Join(a.AppsDir, "demo")
	for _, p := range []string{root + "/shared/sub", root + "/releases/r-0001", root + "/.trash", a.stateDir("demo")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for f, text := range map[string]string{
		a.stateDir("demo") + "/state.json": "{}", d + "/outside": "outside", root + "/shared/a.txt": "hello",
		root + "/shared/.env": "A=secret-one\n# OLD=secret-two\nB=\"x\nsecret-three\"\n", root + "/releases/r-0001/app.js": "needle()",
	} {
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"shared/esc": "../../../outside", "shared/abs": d, "shared/plain.txt": ".env", "current": "releases/r-0001"} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	return a, root
}

func TestFilesStayInside(t *testing.T) {
	a, _ := testApp(t)
	f, err := a.openApp("demo")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, p := range []string{"../../outside", "shared/esc", "shared/abs/outside", "/etc/passwd", ".trash", ".trash/x", "shared/../.trash/x", "a\x00b"} {
		if c, err := f.read(wire.FileRead{Path: p}); err == nil {
			t.Errorf("read %q gave %q", p, c.Data)
		}
	}
	for _, p := range []string{"shared", "current/app.js", "releases/r-0001/app.js", "shared/.env", "shared/plain.txt", "shared/../current/x", "shared/.env.local", "."} {
		if _, err := f.mustWrite(p); err == nil {
			t.Errorf("%q should be read only", p)
		}
	}
	if p, err := f.mustWrite("/shared/sub/../a.txt"); err != nil || p != "shared/a.txt" {
		t.Errorf("got %q, %v", p, err)
	}
	for _, n := range []string{"", "..", "Demo", "a/b", "-x", "demo-"} {
		if _, err := a.openApp(n); err == nil {
			t.Errorf("app name %q accepted", n)
		}
	}
}

func TestSecretsAreMasked(t *testing.T) {
	a, _ := testApp(t)
	f, _ := a.openApp("demo")
	defer f.Close()
	for _, p := range []string{"shared/.env", "shared/plain.txt"} {
		c, err := f.read(wire.FileRead{Path: p})
		if err != nil || !c.Masked || strings.Contains(string(c.Data), "secret") {
			t.Errorf("%s: %+v %v", p, c, err)
		}
		if !strings.Contains(string(c.Data), "A=") {
			t.Errorf("%s: names should stay visible: %q", p, c.Data)
		}
	}
	var hits []wire.FileHit
	emit := func(v any) error { hits = append(hits, v.(wire.FileHit)); return nil }
	if err := f.search(t.Context(), "secret", emit); err != nil || len(hits) != 0 {
		t.Errorf("search found secrets: %v %v", hits, err)
	}
	if err := f.search(t.Context(), "NEEDLE", emit); err != nil || len(hits) != 1 || hits[0].Path != "current/app.js" || hits[0].Line != 1 {
		t.Errorf("search: %v %v", hits, err)
	}
}

func TestTrash(t *testing.T) {
	a, _ := testApp(t)
	f, _ := a.openApp("demo")
	defer f.Close()
	one, err := f.toTrash("shared/a.txt", "deleted")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("shared/a.txt", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(one.ID); err == nil {
		t.Fatal("restore overwrote a file")
	}
	two, _ := f.toTrash("shared/a.txt", "replaced")
	if _, err := f.restore(one.ID); err != nil {
		t.Fatal(err)
	}
	if b, _ := f.ReadFile("shared/a.txt"); string(b) != "hello" {
		t.Fatalf("restored %q", b)
	}
	f.purge(time.Now().Add(-time.Hour))
	if l, _ := f.trashed(); len(l) != 1 {
		t.Fatalf("purged too early: %v", l)
	}
	f.purge(time.Now().Add(time.Hour))
	if _, err := f.Stat(".trash/" + two.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("not purged")
	}
	for _, id := range []string{"../x", "", "20260101000000-zzzzzzzzzzzz"} {
		if _, err := f.restore(id); err == nil {
			t.Errorf("restored %q", id)
		}
	}
}

func TestEnvFile(t *testing.T) {
	b, err := envFile([]wire.EnvVar{{Key: "A", Value: "x \"y\" $Z `w` \\"}, {Key: "PORT", Value: "1"}})
	if want := "A=\"x \\\"y\\\" \\$Z \\`w\\` \\\\\"\n"; err != nil || string(b) != want {
		t.Errorf("got %q, want %q (%v)", b, want, err)
	}
	for _, v := range []wire.EnvVar{{Key: "A B", Value: ""}, {Key: "A\nLD_PRELOAD", Value: ""}, {Key: "A", Value: "\x00"}} {
		if _, err := envFile([]wire.EnvVar{v}); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestServiceNames(t *testing.T) {
	for n, want := range map[string]bool{"nginx.service": true, "php8.3-fpm.service": true, "iwos-shop-api@4100.service": true, "ssh.service": false, "iwos-agent.service": false, "nginx.service evil": false, "--now": false} {
		if managed.MatchString(n) != want {
			t.Errorf("%q: want %v", n, want)
		}
	}
}
