//go:build box

package agent

import (
	"context"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func TestUpdatesFromElsewhere(t *testing.T) {
	b := newBox(t)
	b.sh("bash /root/existing.sh; rm -f /var/lib/iwos-agent/updates.json; mkdir -p /srv/oldsite/routes; echo 1 > /srv/oldsite/routes/a.js")
	was := updatePace
	updatePace = time.Second
	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeWatch}, nil) // it only reads
	run := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool)
		go func() { b.a.watchUpdates(ctx); close(done) }()
		return func() { cancel(); <-done }
	}
	stop := run()
	t.Cleanup(func() {
		stop()
		updatePace = was
		b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeManage}, nil)
	})
	next := func(when string) wire.AppUpdate {
		t.Helper()
		for range 80 {
			b.a.updates.mu.Lock()
			q := b.a.updates.Queue
			if len(q) > 0 {
				b.a.updates.Queue = q[1:]
				b.a.saveUpdates() // as after sending
				b.a.updates.mu.Unlock()
				t.Logf("%s: %+v", when, q[0])
				return q[0]
			}
			b.a.updates.mu.Unlock()
			time.Sleep(time.Second)
		}
		t.Fatalf("%s: nothing was noticed", when)
		panic("")
	}
	ann := func(script string) {
		b.sh(`runuser -u ann -- env HOME=/home/ann PATH=/opt/node/bin:$PATH bash -ec 'pm2() { node /opt/pm2/node_modules/pm2/bin/pm2 "$@" >/dev/null; }; cd /home/ann; ` + script + `'`)
	}
	push := `git -C shop.git log -1 >/dev/null; rm -rf push; git clone -q shop.git push; echo %s > push/version; git -C push -c user.name="Ana B" -c user.email=a@b commit -qam "Version %s"; git -C push push -q; `
	version := func(v string) string { return strings.ReplaceAll(push, "%s", v) }
	time.Sleep(4 * time.Second)

	ann(version("two") + `git -C shop pull -q; sleep 6; cp shop/version shop/built; pm2 restart shop single`)
	u := next("a pull, a build and a restart")
	if u.State != wire.UpdateRuns || !slices.Equal(u.Apps, []string{"shop", "single"}) || u.Message != "Version two" || u.Author != "Ana B" || u.Branch != "main" || len(u.Commit) != 40 {
		t.Fatalf("%+v", u)
	}

	stop() // the agent is away while it happens
	ann(version("three") + `git -C shop pull -q; sleep 2; echo crash > shop/built; pm2 restart shop single || true`)
	stop = run()
	if u = next("an update that crashes"); u.State != wire.UpdateStopped && u.State != wire.UpdateCrashes || u.Message != "Version three" {
		t.Fatalf("%+v", u)
	}
	ann(`echo three > shop/built; pm2 restart shop single`)
	if u = next("repaired"); u.State != wire.UpdateBack {
		t.Fatalf("%+v", u)
	}

	b.sh(`echo 22 > /srv/oldsite/routes/a.js; sleep 1; systemctl restart oldsite`)
	if u = next("copied files, no Git"); u.State != wire.UpdateRuns || u.Commit != "" || !slices.Equal(u.Apps, []string{"oldsite"}) || u.Dir != "/srv/oldsite" {
		t.Fatalf("%+v", u)
	}
	b.sh(`echo 'process.exit(1)' > /srv/oldsite/server.js; systemctl restart oldsite`)
	// Something else goes on, so the list is read more often than these files.
	ann(version("four") + `git -C shop pull -q; pm2 restart shop single`)
	first, second := next("one of two at once"), next("the other")
	if u = first; u.Commit != "" {
		u = second
	}
	if u.State != wire.UpdateStopped && u.State != wire.UpdateCrashes {
		t.Fatalf("%+v", u)
	}

	var before, after syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &before)
	at := time.Now()
	quiet := New("test")
	quiet.StateDir = t.TempDir()
	quiet.updates.Apps, quiet.updates.Open = map[string]*knownApp{}, map[string]*change{}
	for n := range 15 { // five minutes of looks
		quiet.lookForUpdates(context.Background(), n)
	}
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &after)
	t.Logf("five minutes of looks: %s, %d ms of processor", time.Since(at), (after.Utime.Nano()+after.Stime.Nano()-before.Utime.Nano()-before.Stime.Nano())/1e6)
	if in, err := os.Stat("/var/lib/iwos-agent/updates.json"); err != nil || in.Mode().Perm() != 0o600 {
		t.Error(in, err)
	}
}
