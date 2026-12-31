package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func tree(t *testing.T, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCommitOfAFolder(t *testing.T) {
	root := tree(t, "cms/server/index.js")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Ana", "-c", "user.email=ana@example.test"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	sub := filepath.Join(root, "cms/server")
	git("init", "-q", "-b", "main")
	if v := codeVersion(sub); v != "" {
		t.Fatalf("no commit yet: %q", v)
	}
	git("add", ".")
	git("commit", "-qm", "one")
	same := func(when string) {
		t.Helper()
		if v, want := codeVersion(sub), git("rev-parse", "HEAD"); v != want {
			t.Fatalf("%s: %q, want %q", when, v, want)
		}
	}
	same("from a folder further down")
	git("pack-refs", "--all")
	same("packed")
	git("commit", "-qm", "two", "--allow-empty")
	same("newer than what is packed")
	git("checkout", "-q", "--detach")
	same("detached")
	if err := os.WriteFile(filepath.Join(root, ".git/HEAD"), []byte("ref: refs/../../../etc/hostname\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v := codeVersion(sub); v != "" {
		t.Fatalf("a path out of the folder: %q", v)
	}
}

func TestVersionWithoutGit(t *testing.T) {
	root := tree(t, "package.json", "src/routes/a.js", "node_modules/x/index.js", "uploads/evil.php", "log/x.js", "db.sqlite", ".cache/y.js")
	was := filesVersion(root)
	touch := func(f string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, f), []byte("longer"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"node_modules/x/index.js", "uploads/evil.php", "log/x.js", "db.sqlite", ".cache/y.js"} {
		if touch(f); filesVersion(root) != was {
			t.Errorf("%s isn't the app's code", f)
		}
	}
	if touch("src/routes/a.js"); filesVersion(root) == was {
		t.Error("a changed file wasn't noticed")
	}
}

func TestWhereTheCodeIs(t *testing.T) {
	root := tree(t, "shop/package.json", "shop/server/index.js", "plain/run.py")
	for _, v := range []struct{ dir, start, want string }{
		{root + "/shop", "npm", root + "/shop"},
		{"/home/ana", root + "/shop/server/index.js", root + "/shop"},
		{"", "/usr/bin/node " + root + "/shop/node_modules/.bin/next", root + "/shop"},
		{root + "/plain", root + "/plain/run.py", root + "/plain"},
		{"/home/ana", "/usr/bin/npm", ""},
		{"/", "/usr/sbin/thing", ""},
	} {
		if got := codeDir(v.dir, v.start); got != v.want {
			t.Errorf("%s, %s: %q, want %q", v.dir, v.start, got, v.want)
		}
	}
}

func TestHowAnUpdateEnds(t *testing.T) {
	ref := wire.RunRef{Runner: wire.RunnerSystemd, Name: "web"}
	at := time.Now().Unix()
	app := func(state string, restarts int, since int64) *wire.RunApp {
		return &wire.RunApp{RunRef: ref, State: state, Restarts: restarts, Since: since}
	}
	for name, v := range map[string]struct {
		up    bool
		now   func(n int) *wire.RunApp
		looks int
		want  []string
	}{
		"built, then restarted": {true, func(n int) *wire.RunApp {
			if n < 10 {
				return app("running", 0, at-900)
			}
			return app("running", 0, at+200)
		}, 30, []string{"runs"}},
		"stopped for the build": {true, func(n int) *wire.RunApp {
			if n < 10 {
				return app("stopped", 0, 0)
			}
			return app("running", 0, at+200)
		}, 30, []string{"runs"}},
		"never restarted": {true, func(int) *wire.RunApp { return app("running", 0, at-900) }, 100, []string{"waits"}},
		"given up":        {true, func(int) *wire.RunApp { return app("failed", 16, 0) }, 300, []string{"stopped"}},
		"gone":            {true, func(int) *wire.RunApp { return nil }, 300, []string{"stopped"}},
		"crashes, then repaired": {true, func(n int) *wire.RunApp {
			if n < 20 {
				return app([]string{"running", "starting"}[n%2], n, at+int64(n))
			}
			return app("running", 20, at+20)
		}, 300, []string{"crashes", "back"}},
		"was down before, and still is": {false, func(int) *wire.RunApp { return app("stopped", 0, 0) }, 300, nil},
		"was down before, and now runs": {false, func(int) *wire.RunApp { return app("running", 0, at+5) }, 300, []string{"runs"}},
	} {
		c := &change{Apps: []string{runKey(ref)}, Up: v.up, At: at, Restarts: map[string]int{}}
		var got []string
		over := false
		for n := 0; n < v.looks && !over; n++ {
			var l []wire.RunApp
			if x := v.now(n); x != nil {
				l = append(l, *x)
			}
			var state string
			if state, over = c.look(l); state != "" && state != c.Told {
				got, c.Told = append(got, state), state
			}
		}
		if !slices.Equal(got, v.want) || !over {
			t.Errorf("%s: %v (over: %t), want %v", name, got, over, v.want)
		}
	}
}
