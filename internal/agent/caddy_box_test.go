//go:build box

package agent

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const boxCaddyfile = `{
	local_certs
}

old.test, www.old.test {
	reverse_proxy 127.0.0.1:{$OLD_PORT}
}
`

// secure asks the local web server over HTTPS, and says which certificate came.
func secure(host, path string, edit func(*http.Request)) (res *http.Response, body, cert string, err error) {
	tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, "127.0.0.1:443")
	}}
	req, _ := http.NewRequest("GET", "https://"+host+path, nil)
	if edit != nil {
		edit(req)
	}
	if res, err = tr.RoundTrip(req); err != nil {
		return
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res, string(b), string(res.TLS.PeerCertificates[0].Signature), err
}

func TestCaddy(t *testing.T) {
	b := newBox(t)
	if !exists("/usr/bin/caddy") && !aptHas(context.Background(), "caddy") {
		t.Skip("this Ubuntu has no Caddy of its own")
	}
	b.clean("tea", "leaf")
	b.sh(`systemctl disable -q --now nginx; systemctl stop fake-old other-caddy 2>/dev/null; [ -e /usr/bin/caddy ] || DEBIAN_FRONTEND=noninteractive apt-get install -y -qq caddy >/dev/null 2>&1
rm -rf /etc/caddy/iwos /root/old && mkdir -p /root/old /etc/systemd/system/caddy.service.d && echo 'the old site' > /root/old/index.html
systemd-run -q --unit=fake-old -p WorkingDirectory=/root/old python3 -m http.server 3000 --bind 127.0.0.1
printf '[Service]\nEnvironment=OLD_PORT=3000\n' > /etc/systemd/system/caddy.service.d/env.conf
cat > /etc/caddy/Caddyfile <<'C'
` + boxCaddyfile + `C
systemctl daemon-reload; systemctl enable -q caddy; systemctl restart caddy`)
	defer b.sh("systemctl disable -q --now caddy; systemctl stop fake-old; rm -rf /etc/caddy/iwos; systemctl enable -q --now nginx")
	old := func() {
		t.Helper()
		b.soon("the old site", func() bool {
			_, body, _, err := secure("old.test", "/", nil)
			return err == nil && body == "the old site\n"
		})
	}
	old()
	pid := b.sh("systemctl show -p MainPID --value caddy")

	// Looking changes nothing, and finds the site with the port from the service's own variable.
	const state = "find /etc /var/lib/caddy /var/lib/iwos-agent -type f -printf '%p %s %T@\n' | sort | sha256sum"
	before := b.sh(state)
	var sv wire.Survey
	b.must(wire.OpSurvey, nil, &sv)
	if b.sh(state) != before {
		t.Fatal("looking changed something")
	}
	if len(sv.Sites) != 1 || sv.Sites[0].Host != "old.test" || len(sv.Sites[0].Aliases) != 1 || sv.Sites[0].Proxy != "http://127.0.0.1:3000" || sv.Sites[0].Server != "Caddy" || !strings.Contains(strings.Join(sv.Notes, " "), "Caddy serves the web here") {
		t.Fatalf("%+v", sv)
	}
	var st wire.Stack
	b.must(wire.OpStackInfo, nil, &st)
	if !st.Caddy {
		t.Fatal("the panel would install Nginx")
	}
	b.refused(wire.OpStackInstall, wire.StackInstall{Stack: wire.Stack{Nginx: true}}, "Caddy serves the web")

	// A Node.js app, deployed before it has a domain, then with one.
	b.sh(`rm -rf /root/tea /srv/git && mkdir -p /root/tea /srv/git && cd /root/tea && cat > server.js <<'JS'
require('http').createServer((q, r) => setTimeout(() => r.end(process.env.WORD + ' ' + q.headers['x-real-ip'] + ' ' + q.headers['x-forwarded-proto'] + ' ' + q.url), q.url === '/slow' ? 2500 : 0)).listen(process.env.PORT, '127.0.0.1')
JS
git init -q -b main . && git config user.email t@example.com && git config user.name T && git add . && git commit -qm one && git clone -q --bare . /srv/git/tea.git && (id git || useradd -m git) >/dev/null 2>&1 && chown -R git:git /srv/git && mkdir -p /home/git/.ssh && chown -R git:git /home/git`)
	spec := wire.AppSpec{Name: "tea", Kind: wire.KindNode, Node: "22", Repo: "git@127.0.0.1:/srv/git/tea.git", Branch: "main", Start: "node server.js", Port: 4300, HealthPath: "/", HealthSecs: 20, MemoryMB: 256}
	var p wire.ProvisionResult
	b.must(wire.OpAppProvision, spec, &p)
	b.sh("echo '" + p.DeployKey + "' >> /home/git/.ssh/authorized_keys && chown -R git:git /home/git/.ssh && chmod 700 /home/git/.ssh && chmod 600 /home/git/.ssh/authorized_keys")
	deploy := func(rel, word string) {
		t.Helper()
		b.must(wire.OpAppDeploy, wire.Deploy{Spec: spec, Release: rel, Env: []wire.EnvVar{{Key: "WORD", Value: word}}}, nil)
	}
	deploy("r-0001", "one")
	deploy("r-0002", "two") // on the second port now
	cert, key := selfSigned("tea.test")
	site := wire.Site{Host: "tea.test", Kind: "app", App: &spec, Cert: cert, Key: key, Proxied: true}
	b.must(wire.OpSiteApply, site, nil)
	tea := func(want string) string {
		t.Helper()
		var c string
		b.soon("tea says "+want, func() bool {
			_, body, got, err := secure("tea.test", "/x", func(r *http.Request) { r.Header.Set("CF-Connecting-IP", "6.6.6.6") })
			c = got
			return err == nil && body == want+" 127.0.0.1 https /x" // only Cloudflare may name the visitor
		})
		return c
	}
	first := tea("two")
	b.page("tea.test", "/x", 308, "")
	old()
	if got := b.sh("stat -c '%U %G %a' /etc/caddy/iwos/cert-tea.test-*.key /etc/caddy/Caddyfile"); got != "root caddy 640\nroot root 644" {
		t.Fatal(got)
	}

	// A deploy breaks no request that is under way, not even a slow one. Caddy
	// itself drops the odd connection that opens in the moment of a reload, also
	// without the panel, so a few of those are fine.
	var stop atomic.Bool
	var dropped atomic.Int32
	fails, done := make(chan string, 10000), make(chan int)
	for _, host := range []string{"old.test", "tea.test", "tea.test"} {
		go func() {
			n := 0
			for ; !stop.Load(); n++ {
				path := "/"
				if host == "tea.test" && n%10 == 5 {
					path = "/slow"
				}
				start := time.Now()
				if res, _, _, err := secure(host, path, nil); err != nil && time.Since(start) < 300*time.Millisecond {
					dropped.Add(1)
				} else if err != nil || res.StatusCode != 200 {
					fails <- fmt.Sprint(host, path, " ", err)
				}
			}
			done <- n
		}()
	}
	deploy("r-0003", "three")
	time.Sleep(time.Second)
	stop.Store(true)
	if n := <-done + <-done + <-done; n < 30 || len(fails) > 0 {
		t.Fatalf("%d requests, %d failed: %s", n, len(fails), <-fails)
	}
	if n := dropped.Load(); n > 10 {
		t.Fatalf("%d connections dropped", n)
	}
	tea("three")

	// A renewed certificate is used, and the one before it is gone.
	site.Cert, site.Key = selfSigned("tea.test")
	b.must(wire.OpSiteApply, site, nil)
	if tea("three") == first || b.sh("ls /etc/caddy/iwos/cert-* | wc -l") != "2" {
		t.Fatal("still the certificate from before")
	}

	// What can't work leaves everything as it was.
	files := func() string {
		return b.sh("cd /etc/caddy && find . -type f -exec sha256sum {} + | sort -k2; stat -c '%n %U %G %a' Caddyfile iwos iwos/*")
	}
	was := files()
	bad := site
	bad.Key = key
	b.refused(wire.OpSiteApply, bad, "nothing was changed")
	b.refused(wire.OpSiteApply, wire.Site{Host: "new.test", Kind: "port", Port: 3000, Cert: "no", Key: "no"}, "nothing was changed")
	b.refused(wire.OpSiteApply, wire.Site{Host: "www.old.test", Kind: "port", Port: 3000}, "the panel didn't write")
	b.refused(wire.OpAppProvision, wire.AppSpec{Name: "leaf", Kind: wire.KindStatic, Port: 4310, MemoryMB: 256}, "Caddy serves the web")
	if now := files(); now != was {
		t.Fatalf("something was left behind:\n%s\n---\n%s", was, now)
	}
	old()
	tea("three")
	if got := b.sh("systemctl show -p ActiveState --value caddy"); got != "active" {
		t.Fatal("systemd was left waiting: " + got)
	}

	// One that only fails when it goes live, as another program has the port.
	b.sh("cp -p /etc/caddy/Caddyfile /root/good && printf 'http://busy.test:3000 {\n\tbind 127.0.0.1\n}\n' >> /etc/caddy/Caddyfile")
	b.refused(wire.OpSiteApply, wire.Site{Host: "new.test", Kind: "port", Port: 3000}, "taken back")
	b.sh("cp -p /root/good /etc/caddy/Caddyfile")
	b.must(wire.OpSiteApply, site, nil)
	if got := b.sh("systemctl show -p ActiveState --value caddy"); got != "active" {
		t.Fatal("systemd was left waiting: " + got)
	}
	old()
	tea("three")

	// Someone breaks the Caddyfile. Caddy goes on with what it has.
	b.sh("cp -p /etc/caddy/Caddyfile /root/good && echo 'nonsense {{{' >> /etc/caddy/Caddyfile")
	b.refused(wire.OpSiteApply, wire.Site{Host: "new.test", Kind: "port", Port: 3000}, "Caddy can't read its own Caddyfile")
	b.refused(wire.OpAppDeploy, wire.Deploy{Spec: spec, Release: "r-0004", Env: []wire.EnvVar{{Key: "WORD", Value: "four"}}}, "nothing was changed")
	tea("three")
	old()
	b.sh("cp -p /root/good /etc/caddy/Caddyfile")

	// The other kinds. Without a certificate from the panel, Caddy gets one.
	hash, _ := bcrypt.GenerateFromPassword([]byte("pw"), 10)
	b.must(wire.OpSiteApply, wire.Site{Host: "port.test", Kind: "port", Port: 3000, AuthUser: "me", AuthHash: string(hash), NoIndex: true}, nil)
	b.soon("Caddy's own certificate", func() bool {
		res, _, _, err := secure("port.test", "/", nil)
		return err == nil && res.StatusCode == 401
	})
	res, body, _, err := secure("port.test", "/", func(r *http.Request) { r.SetBasicAuth("me", "pw") })
	if err != nil || body != "the old site\n" || !strings.Contains(res.Header.Get("X-Robots-Tag"), "noindex") {
		t.Fatal(err, body, res)
	}
	b.must(wire.OpSiteApply, wire.Site{Host: "go.test", Kind: "redirect", Redirect: "https://old.test/", KeepPath: true}, nil)
	b.soon("the redirect", func() bool {
		res, _, _, err := secure("go.test", "/a?b=1", nil)
		return err == nil && res.StatusCode == 301 && res.Header.Get("Location") == "https://old.test/a?b=1"
	})
	b.must(wire.OpSiteApply, wire.Site{Host: "*.wild.test", Kind: "port", Port: 3000}, nil)
	b.page("x.wild.test", "/", 200, "the old site")

	// A setup script puts its own Caddyfile there again.
	b.sh("cat > /etc/caddy/Caddyfile <<'C'\n" + boxCaddyfile + "C\nsystemctl reload caddy")
	if _, _, _, err := secure("tea.test", "/", nil); err == nil {
		t.Fatal("this should have cut the panel's sites off")
	}
	b.must(wire.OpSurvey, nil, &sv)
	if !strings.Contains(strings.Join(sv.Notes, " "), "is gone from /etc/caddy/Caddyfile") || len(sv.Sites) != 1 {
		t.Fatalf("%+v", sv)
	}
	deploy("r-0005", "five")
	tea("five")
	old()

	if b.sh("systemctl show -p MainPID --value caddy") != pid {
		t.Fatal("Caddy was restarted")
	}

	// While Caddy is down, a deploy works and nothing takes its place.
	b.sh("systemctl stop caddy")
	b.refused(wire.OpSiteApply, site, "isn't running")
	b.refused(wire.OpStackInstall, wire.StackInstall{Stack: wire.Stack{Nginx: true}}, "isn't running")
	deploy("r-0006", "six")
	b.sh("systemctl start caddy")
	tea("six")

	// Afterwards the Caddyfile is the one from before.
	for _, h := range []string{"port.test", "go.test", "*.wild.test"} {
		b.must(wire.OpSiteRemove, wire.SiteRef{Host: h}, nil)
	}
	tea("six")
	b.must(wire.OpSiteRemove, wire.SiteRef{Host: "tea.test"}, nil)
	if d, _ := os.ReadFile("/etc/caddy/Caddyfile"); string(d) != boxCaddyfile {
		t.Fatalf("%s", d)
	}
	b.a.dropSites(context.Background(), "tea")
	if l := b.sh("ls /etc/caddy/iwos"); l != "" {
		t.Fatal("left over: " + l)
	}
	if _, _, _, err := secure("tea.test", "/", nil); err == nil {
		t.Fatal("a removed site still answers")
	}
	old()

	// A Caddyfile for one site, without braces, has no room for another.
	b.sh("printf 'old.test\\nreverse_proxy 127.0.0.1:3000\\ntls internal\\n' > /etc/caddy/Caddyfile && systemctl reload caddy")
	b.refused(wire.OpSiteApply, wire.Site{Host: "new.test", Kind: "port", Port: 3000}, "nothing was changed")
	old()
	b.sh("[ $(wc -l < /etc/caddy/Caddyfile) = 3 ]")

	// Not the service: hands off.
	b.sh("systemctl stop caddy; systemd-run -q --unit=other-caddy caddy file-server --listen :80 --root /root/old; sleep 1")
	defer b.sh("systemctl stop other-caddy")
	b.refused(wire.OpSiteApply, site, "started by hand")
}
