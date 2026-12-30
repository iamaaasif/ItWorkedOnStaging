//go:build box

package agent

// These tests change the machine they run on: they install packages, create
// users and turn on a firewall. Run them only in a throwaway container, with
// make box.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/smtp"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

type box struct {
	*testing.T
	a *Agent
}

func newBox(t *testing.T) box {
	if os.Getenv("IWOS_BOX") == "" {
		t.Skip("only for the test container")
	}
	a := New("test")
	a.WordPress = "http://127.0.0.1:9100"
	if err := os.MkdirAll(a.StateDir, 0o700); err != nil { // the installer does this
		t.Fatal(err)
	}
	return box{t, a}
}

// call goes through the same door as the panel, JSON included.
func (b box) call(op string, in, out any) (string, error) {
	body, _ := json.Marshal(in)
	var log strings.Builder
	res, err := b.a.handle(context.Background(), op, body, func(v any) error {
		if p, ok := v.(wire.Progress); ok && (p.Line != "" || p.Done) {
			fmt.Fprintf(&log, "%s: %s\n", p.Step, p.Line)
		}
		return nil
	})
	if err == nil && out != nil {
		d, _ := json.Marshal(res)
		err = json.Unmarshal(d, out)
	}
	return log.String(), err
}

func (b box) must(op string, in, out any) string {
	b.Helper()
	start := time.Now()
	log, err := b.call(op, in, out)
	if err != nil {
		b.Fatalf("%s: %v\n%s", op, err, log[max(0, len(log)-3000):])
	}
	b.Logf("%s: %v", op, time.Since(start).Round(time.Millisecond))
	return log
}

func (b box) refused(op string, in any, want string) {
	b.Helper()
	if _, err := b.call(op, in, nil); err == nil || !strings.Contains(err.Error(), want) {
		b.Fatalf("%s should fail with %q, got %v", op, want, err)
	}
}

func (b box) sh(script string) string {
	b.Helper()
	out, err := run(context.Background(), "bash", "-c", script)
	if err != nil {
		b.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(out)
}

// clean removes what an earlier run left behind.
func (b box) clean(apps ...string) {
	for _, n := range apps {
		for _, d := range b.dbs(n) {
			_ = dropLocalDB(context.Background(), d)
		}
		b.sh("rm -rf /srv/iwos/apps/" + n + " /srv/iwos/trash/" + n + " /var/lib/iwos-agent/apps/" + n + " /etc/cron.d/iwos-" + n + " /etc/php/*/fpm/pool.d/iwos-" + n + ".conf")
		b.a.dropSites(context.Background(), n)
	}
}

func (b box) dbs(app string) []string { st, _ := b.a.loadState(app); return st.DBs }

// get asks the local web server for a page of a site.
func (b box) get(host, path string) (int, string) {
	b.Helper()
	req, _ := http.NewRequest("GET", "http://127.0.0.1"+path, nil)
	req.Host = host
	res, err := (&http.Transport{}).RoundTrip(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	d, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(d)
}

func (b box) page(host, path string, code int, want string) {
	b.Helper()
	var c int
	var body string
	for range 15 { // nginx reloads in the background
		if c, body = b.get(host, path); c == code && strings.Contains(body, want) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	b.Fatalf("%s%s: got %d, want %d with %q\n%.1500s", host, path, c, code, want, body)
}

func (b box) soon(what string, fn func() bool) {
	b.Helper()
	for range 140 {
		if fn() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	b.Fatal("timed out waiting for " + what)
}

func selfSigned(names ...string) (cert, key string) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	c, _ := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	kb, _ := x509.MarshalECPrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c})), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
}

var boxRepo = wire.Repo{URL: "s3:http://127.0.0.1:9000/backups/one", KeyID: "k", Secret: "s", Password: "recovery-key", Region: "us-east-1"}

func db(name string) wire.Database {
	return wire.Database{Engine: "mysql", Name: name, User: name, Password: "pw-" + name}
}

func dbEnv(d wire.Database) []wire.EnvVar {
	return []wire.EnvVar{{Key: "DB_HOST", Value: "127.0.0.1"}, {Key: "DB_PORT", Value: "3306"}, {Key: "DB_NAME", Value: d.Name}, {Key: "DB_USER", Value: d.User}, {Key: "DB_PASSWORD", Value: d.Password}}
}

// boxPHP is the version that this Ubuntu ships, so nothing comes from elsewhere.
var boxPHP = map[bool]string{true: "8.1", false: "8.3"}[strings.Contains(readFile("/etc/os-release"), `VERSION_ID="22.04"`)]

func TestStack(t *testing.T) {
	b := newBox(t)
	var s wire.Stack
	b.must(wire.OpStackInstall, wire.Stack{Nginx: true, PHP: []string{boxPHP}, MariaDB: true, Redis: true}, &s)
	if !s.Nginx || !s.MariaDB || !s.Redis || len(s.PHP) != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestWordPress(t *testing.T) {
	b := newBox(t)
	b.clean("blog", "blog-copy")
	b.sh("rm -rf /tmp/restic-lock; systemctl restart s3") // an empty store
	spec := wire.AppSpec{Name: "blog", Kind: wire.KindWordPress, PHP: boxPHP, Port: 4200, MemoryMB: 512}
	d := db("blog")
	env := append(dbEnv(d), wire.EnvVar{Key: "MY_SETTING", Value: `it's "quoted" $HOME \ ok`}, wire.EnvVar{Key: "WP_DEBUG", Value: "false"})
	b.must(wire.OpAppProvision, spec, nil)
	b.must(wire.OpDBCreate, wire.AppDB{App: "blog", Database: d}, nil)
	b.must(wire.OpAppSetup, wire.AppSetup{Spec: spec, Env: env, DB: d, URL: "http://blog.test", Title: "Box's blog", User: "admin", Email: "a@example.com", Password: "long enough! pw"}, nil)
	site := wire.Site{Host: "blog.test", Kind: "app", App: &spec}
	b.must(wire.OpSiteApply, site, nil)
	b.page("blog.test", "/", 200, "Box&#039;s blog")
	b.page("blog.test", "/xmlrpc.php", 403, "")
	b.page("blog.test", "/wp-config.php", 403, "")
	b.page("blog.test", "/hello-world/", 200, "Hello world")
	b.sh("echo '<?php echo 1;' > /srv/iwos/apps/blog/shared/public/wp-content/uploads/x.php")
	b.page("blog.test", "/wp-content/uploads/x.php", 403, "")

	login := func(pw string) int {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, _ := http.NewRequest("POST", "http://127.0.0.1/wp-login.php", strings.NewReader(url.Values{"log": {"admin"}, "pwd": {pw}}.Encode()))
		req.Host = "blog.test"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if login("long enough! pw") != 302 || login("wrong") != 200 {
		t.Fatal("login doesn't tell right from wrong")
	}
	// Env vars reach the site, and its secrets stay out of the file viewer.
	wp := func(cmd string) string {
		return b.sh("cd / && runuser -u iwos-blog -- " + b.a.wp(spec) + " " + cmd)
	}
	if got := wp(`eval 'echo MY_SETTING;'`); got != `it's "quoted" $HOME \ ok` {
		t.Fatal("constant: " + got)
	}
	if strings.Contains(b.sh("cat /srv/iwos/apps/blog/shared/public/wp-config.php"), "pw-blog") {
		t.Fatal("the password is in wp-config.php")
	}
	b.sh("bash -n /var/lib/iwos-agent/apps/blog/cron.sh && runuser -u iwos-blog -- /bin/bash /var/lib/iwos-agent/apps/blog/cron.sh 0")
	var st wire.AppStatus
	b.must(wire.OpAppStatus, wire.AppRef{App: "blog"}, &st)
	if st.State != "running" {
		t.Fatalf("%+v", st)
	}

	// --- backup, damage, restore in place
	b.refused(wire.OpBackupRun, wire.BackupRun{Repo: wire.Repo{URL: "s3:ftp://x", KeyID: "k", Secret: "s", Password: "p"}, Spec: spec}, "destination")
	b.must(wire.OpBackupTest, boxRepo, nil)
	wrong := boxRepo
	wrong.Password = "other"
	b.refused(wire.OpBackupTest, wrong, "recovery key")
	var res wire.BackupResult
	t.Log(b.must(wire.OpBackupRun, wire.BackupRun{Repo: boxRepo, Spec: spec, DBs: []wire.Database{d}, Keep: wire.Keep{Last: 3}}, &res))
	if res.New.ID == "" || len(res.Left) != 1 {
		t.Fatalf("%+v", res)
	}
	wp("post create --post_title=Later --post_status=publish")
	b.sh("rm -rf /srv/iwos/apps/blog/shared/public/wp-content/themes /srv/iwos/apps/blog/shared/public/wp-config.php")
	b.sh("mariadb blog -e 'CREATE TABLE extra (a INT)'")
	back := wire.Restore{Repo: boxRepo, Snapshot: res.New.ID, From: "blog", FromDBs: []string{"blog"}, Spec: spec, Env: env, Files: true, Data: true, DBs: []wire.Database{d}}
	t.Log(b.must(wire.OpBackupRestore, back, nil))
	b.page("blog.test", "/", 200, "Hello world")
	if c, body := b.get("blog.test", "/"); c != 200 || strings.Contains(body, "Later") || b.sh("mariadb -N blog -e \"SHOW TABLES LIKE 'extra'\"") != "" {
		t.Fatal("the restore kept what came after the backup")
	}

	// --- restore as a copy with its own name, database and address
	copySpec := spec
	copySpec.Name, copySpec.Port = "blog-copy", 4202
	d2 := db("blog_copy")
	b.must(wire.OpAppProvision, copySpec, nil)
	b.must(wire.OpDBCreate, wire.AppDB{App: "blog-copy", Database: d2}, nil)
	b.must(wire.OpBackupRestore, wire.Restore{Repo: boxRepo, Snapshot: res.New.ID, From: "blog", FromDBs: []string{"blog"}, Spec: copySpec, Env: dbEnv(d2), Files: true, Data: true, DBs: []wire.Database{d2}, URL: "http://copy.test"}, nil)
	b.must(wire.OpSiteApply, wire.Site{Host: "copy.test", Kind: "app", App: &copySpec, NoIndex: true, AuthUser: "me", AuthHash: mailHash("pw")}, nil)
	b.page("copy.test", "/", 401, "")
	if body := b.sh("curl -fsS -u me:pw -H 'Host: copy.test' http://127.0.0.1/"); !strings.Contains(body, "http://copy.test") || strings.Contains(body, "http://blog.test") {
		t.Fatal("the copy still points to the original")
	}
	// Reloading Nginx doesn't cut off the pages it is sending.
	if out := b.sh("for i in $(seq 20); do systemctl reload nginx; curl -sS -H 'Host: blog.test' http://127.0.0.1/ 2>&1 | grep -q '</html>' || echo cut; done"); out != "" {
		t.Errorf("reloading Nginx cut off pages: %s", out)
	}
	// A page that is still being made survives a reload of PHP.
	b.sh("echo '<?php usleep(3000000); echo \"slow but whole\";' > /srv/iwos/apps/blog/shared/public/slow.php; chown iwos-blog: /srv/iwos/apps/blog/shared/public/slow.php")
	if out := b.sh("(sleep 1; systemctl reload php" + boxPHP + "-fpm) & curl -sS -H 'Host: blog.test' http://127.0.0.1/slow.php 2>&1; wait"); out != "slow but whole" {
		t.Errorf("a reload cut off a page: %q", out)
	}
	if strings.Contains(b.sh("cat /srv/iwos/apps/blog-copy/shared/public/wp-config.php"), "/apps/blog/") {
		t.Fatal("the copy uses the original's database")
	}

	// --- downloads
	for _, x := range []wire.BackupDump{{SnapshotRef: wire.SnapshotRef{Repo: boxRepo, Snapshot: res.New.ID}, App: "blog"}, {SnapshotRef: wire.SnapshotRef{Repo: boxRepo, Snapshot: res.New.ID}, App: "blog", DB: "blog"}} {
		n, head := 0, []byte(nil)
		body, _ := json.Marshal(x)
		if _, err := b.a.handle(context.Background(), wire.OpBackupDump, body, func(v any) error {
			p := v.(wire.Bytes).Data
			if n += len(p); len(head) < 4000 {
				head = append(head, p...)
			}
			return nil
		}); err != nil || n < 10000 {
			t.Fatalf("dump: %d bytes, %v", n, err)
		}
		if x.DB == "" && string(head[:2]) != "PK" || x.DB != "" && !strings.Contains(string(head), "MariaDB dump") {
			t.Fatalf("dump starts with %.100q", head)
		}
	}
	b.must(wire.OpBackupForget, wire.SnapshotRef{Repo: boxRepo, Snapshot: res.New.ID}, nil)

	// --- trash and back, then gone for good without breaking the web server
	b.must(wire.OpAppTrash, wire.AppRef{App: "blog-copy"}, nil)
	b.must(wire.OpAppRestore, wire.Activate{Spec: copySpec, Env: dbEnv(d2)}, nil)
	if !strings.Contains(b.sh("curl -fsS -u me:pw -H 'Host: copy.test' http://127.0.0.1/"), "Hello world") {
		t.Fatal("not back from the trash")
	}
	b.must(wire.OpAppTrash, wire.AppRef{App: "blog-copy"}, nil)
	b.sh("date -u -d '-8 days' +%Y-%m-%dT%H:%M:%SZ | tr -d '\\n' > /srv/iwos/trash/blog-copy/at")
	b.a.emptyTrash(context.Background())
	b.sh("nginx -t && ! test -e /etc/nginx/conf.d/iwos-site-copy.test.conf")
	if out := b.sh("mariadb -N -e 'SHOW DATABASES'"); strings.Contains(out, "blog_copy") || !strings.Contains(out, "blog") {
		t.Fatal(out)
	}
	b.page("blog.test", "/", 200, "Hello world")
}

func mailHash(pw string) string {
	h, _ := bcrypt.GenerateFromPassword([]byte(pw), 10)
	return string(h)
}

func TestPHPAndStatic(t *testing.T) {
	b := newBox(t)
	b.clean("shop", "docs")
	b.sh(`rm -rf /root/php && mkdir -p /root/php/public /root/php/dist && cd /root/php && cat > public/index.php <<'X'
<?php
$env = parse_ini_file(__DIR__ . '/../.env', false, INI_SCANNER_RAW);
if ($_SERVER['REQUEST_URI'] === '/old') { http_response_code(404); }
echo 'php ', PHP_VERSION, ' ', $_SERVER['REQUEST_URI'], ' ', trim($env['TOKEN'], "'"), ' ', get_current_user(), posix_geteuid() ?: 'root';
X
echo '<h1>static page</h1>' > dist/index.html; echo 'about us' > dist/about.html
git init -q -b main . && git config user.email t@example.com && git config user.name T && git add . && git commit -qm one
rm -rf /srv/git && mkdir -p /srv/git && git clone -q --bare . /srv/git/site.git && (id git || useradd -m git) && chown -R git:git /srv/git && mkdir -p /home/git/.ssh && chown -R git:git /home/git`)
	for _, s := range []wire.AppSpec{{Name: "shop", Kind: wire.KindPHP, PHP: boxPHP, Public: "public", Install: "php -v >/dev/null", Cron: []wire.Cron{{When: "* * * * *", Command: `echo "ran as $(whoami) with $TOKEN 100%" > cron-ran`}}}, {Name: "docs", Kind: wire.KindStatic, Public: "dist"}} {
		s.Repo, s.Branch, s.Port, s.MemoryMB = "git@127.0.0.1:/srv/git/site.git", "main", map[string]int{"shop": 4210, "docs": 4212}[s.Name], 256
		var p wire.ProvisionResult
		b.must(wire.OpAppProvision, s, &p)
		b.sh("echo '" + p.DeployKey + "' >> /home/git/.ssh/authorized_keys && chown -R git:git /home/git/.ssh && chmod 700 /home/git/.ssh && chmod 600 /home/git/.ssh/authorized_keys")
		b.must(wire.OpSiteApply, wire.Site{Host: s.Name + ".test", Kind: "app", App: &s}, nil)
		b.must(wire.OpAppDeploy, wire.Deploy{Spec: s, Release: "r-0001", Env: []wire.EnvVar{{Key: "TOKEN", Value: "abc123"}}}, nil)
	}
	b.page("shop.test", "/any/path", 200, "/any/path abc123")
	b.page("docs.test", "/", 200, "static page")
	b.page("docs.test", "/about", 200, "about us")
	b.page("shop.test", "/.env", 403, "")
	b.soon("cron", func() bool { return exists("/srv/iwos/apps/shop/current/cron-ran") })
	if got := b.sh("cat /srv/iwos/apps/shop/current/cron-ran"); got != "ran as iwos-shop with abc123 100%" {
		t.Fatal(got)
	}

	// --- other kinds of site, HTTPS, and a config that nginx refuses
	cert, key := selfSigned("go.test")
	b.must(wire.OpSiteApply, wire.Site{Host: "go.test", Kind: "redirect", Redirect: "https://shop.test/", KeepPath: true, Cert: cert, Key: key}, nil)
	if out := b.sh("curl -sk --resolve go.test:443:127.0.0.1 -o /dev/null -w '%{http_code} %{redirect_url}' https://go.test/a?b=1"); out != "301 https://shop.test/a?b=1" {
		t.Fatal(out)
	}
	if out := b.sh("curl -sk --resolve nobody.test:443:127.0.0.1 -o /dev/null -w '%{http_code}' https://nobody.test/ || true"); out != "000" {
		t.Errorf("a name nobody set up answers over HTTPS: %s", out)
	}
	if out := b.sh("curl -s -H 'Host: go.test' -o /dev/null -w '%{redirect_url}' http://127.0.0.1/x"); out != "https://go.test/x" {
		t.Fatal(out)
	}
	_, other := selfSigned("go.test")
	b.refused(wire.OpSiteApply, wire.Site{Host: "go.test", Kind: "redirect", Redirect: "https://shop.test/", Cert: cert, Key: other}, "nothing was changed")
	b.sh("nginx -t")
	b.must(wire.OpSiteRemove, wire.SiteRef{Host: "go.test"}, nil)

	// --- zip and unzip
	b.sh("cd /srv/iwos/apps/shop/shared && mkdir -p up/deep && echo hi > up/deep/a.txt && echo SECRET=1 > up/.env")
	var zipped []byte
	body, _ := json.Marshal(wire.FileRef{App: "shop", Path: "shared/up"})
	if _, err := b.a.handle(context.Background(), wire.OpFileZip, body, func(v any) error { zipped = append(zipped, v.(wire.Bytes).Data...); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/srv/iwos/apps/shop/shared/back.zip", zipped, 0o644); err != nil {
		t.Fatal(err)
	}
	b.must(wire.OpFileUnzip, wire.FileRef{App: "shop", Path: "shared/back.zip"}, nil)
	if got := b.sh("cd /srv/iwos/apps/shop/shared/back && find . -type f -printf '%u %P\n'"); got != "iwos-shop deep/a.txt" {
		t.Fatal(got)
	}
	b.sh(`cd /tmp && python3 -c "
import zipfile
z=zipfile.ZipFile('/srv/iwos/apps/shop/shared/evil.zip','w'); z.writestr('../../../../etc/evil','x'); z.close()"`)
	b.refused(wire.OpFileUnzip, wire.FileRef{App: "shop", Path: "shared/evil.zip"}, "unsafe name")
}

func TestSecurity(t *testing.T) {
	b := newBox(t)
	b.sh("rm -f /root/.ssh/authorized_keys " + sshdConf)
	var s wire.Security
	b.must(wire.OpSecurity, nil, &s)
	s.SSHKeysOnly = true
	b.refused(wire.OpSecurityApply, s, "lock you out")
	b.sh("mkdir -p /root/.ssh && ssh-keygen -q -t ed25519 -N '' -f /tmp/k <<< y >/dev/null; cat /tmp/k.pub > /root/.ssh/authorized_keys")
	s.Firewall, s.SSHFrom, s.Web, s.AutoUpdates, s.RebootAt, s.Timezone, s.Also = true, []string{"172.16.0.0/12", "127.0.0.1"}, "cloudflare", true, "04:30", "Asia/Dhaka", []int{8090}
	b.must(wire.OpSecurityApply, s, nil)
	b.sh("ufw allow 9999/tcp") // someone's own rule
	var got wire.Security
	b.must(wire.OpSecurity, nil, &got)
	if !got.Firewall || got.Web != "cloudflare" || len(got.SSHFrom) != 2 || !got.SSHKeysOnly || !got.AutoUpdates || got.RebootAt != "04:30" || got.Timezone != "Asia/Dhaka" || len(got.Also) != 1 {
		t.Fatalf("%+v", got)
	}
	got.SSHFrom, got.Web, got.SSHKeysOnly, got.Also = nil, "all", false, nil
	b.must(wire.OpSecurityApply, got, nil)
	b.must(wire.OpSecurity, nil, &got)
	if got.Web != "all" || len(got.SSHFrom) != 0 || strings.Contains(strings.Join(got.Rules, " "), "8090") || !strings.Contains(strings.Join(got.Rules, " "), "9999") || got.SSHKeysOnly {
		t.Fatalf("%+v", got)
	}

	// --- moving SSH. The socket is how Ubuntu 24.04 does it, the service how 22.04 does.
	answers := func(port string) bool {
		_, err := run(context.Background(), "bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/"+port+"; read -t 3 -N 4 x <&3; [ \"$x\" = SSH- ]")
		return err == nil
	}
	hows := []string{"systemctl stop ssh; systemctl enable --now ssh.socket", "systemctl disable --now ssh.socket; systemctl enable --now ssh"}
	if boxPHP == "8.1" { // its socket doesn't read sshd's settings, and nobody uses it
		hows = hows[1:]
	}
	for _, how := range hows {
		b.sh(how + "; sleep 1")
		if !answers("22") {
			t.Fatal("SSH isn't there to begin with")
		}
		got.SSHPort = 2222
		b.must(wire.OpSecurityApply, got, nil)
		if answers("22") || !answers("2222") {
			t.Fatalf("SSH didn't move with %q", how)
		}
		b.must(wire.OpSecurity, nil, &got)
		if r := strings.Join(got.Rules, " "); got.SSHPort != 2222 || !strings.Contains(r, "2222") || strings.Contains(r, "22/tcp comment 'iwos-ssh'") && !strings.Contains(r, "2222/tcp") {
			t.Fatalf("%+v", got)
		}
		b.sh("python3 -m http.server 2299 >/dev/null 2>&1 & sleep 1")
		got.SSHPort = 2299
		b.refused(wire.OpSecurityApply, got, "already uses port 2299")
		b.sh("pkill -f 'http.server 2299'")
		// A file of someone else's that also sets a port: nothing may change.
		b.sh("echo 'Port 2200' > /etc/ssh/sshd_config.d/50-other.conf; systemctl daemon-reload")
		got.SSHPort = 2223
		b.refused(wire.OpSecurityApply, got, "another SSH config file")
		if !answers("2222") {
			t.Fatal("SSH is gone after a change that failed")
		}
		if r := b.sh("ufw status"); strings.Contains(r, "2223") || !strings.Contains(r, "2222") {
			t.Fatal(r)
		}
		b.sh("rm /etc/ssh/sshd_config.d/50-other.conf; systemctl daemon-reload")
		got.SSHPort = 22
		b.must(wire.OpSecurityApply, got, nil)
		if !answers("22") || answers("2222") {
			t.Fatal("SSH didn't come back to port 22")
		}
	}
}

// Looking into a database: what can be read, and that nothing else is possible.
func TestBrowse(t *testing.T) {
	b := newBox(t)
	b.must(wire.OpStackInstall, wire.Stack{MariaDB: true}, nil)
	d, other := db("browse"), db("neighbour")
	for i, x := range []wire.Database{d, other} {
		b.clean(x.Name)
		b.must(wire.OpAppProvision, wire.AppSpec{Name: x.Name, Kind: wire.KindStatic, Port: 4400 + 2*i}, nil)
		b.must(wire.OpDBCreate, wire.AppDB{App: x.Name, Database: x}, nil)
	}
	t.Cleanup(func() {
		_ = dropLocalDB(context.Background(), d.Name)
		_ = dropLocalDB(context.Background(), other.Name)
	})
	change := func(sql string) (out wire.DBResult) {
		t.Helper()
		b.must(wire.OpDBChange, wire.DBSQL{Database: d, SQL: sql}, &out)
		return
	}
	change("CREATE TABLE `odd `` name` (id INT PRIMARY KEY AUTO_INCREMENT, note TEXT, raw BLOB, at DATETIME)")
	change("CREATE VIEW v AS SELECT id FROM `odd `` name`")
	change("INSERT INTO `odd `` name` (note, raw) SELECT concat('row 100% ', seq), x'00ff' FROM seq_1_to_120")
	if r := change("UPDATE `odd `` name` SET note=NULL WHERE id<=3"); r.Changed != 3 {
		t.Fatalf("%+v", r)
	}
	var tables []wire.DBTable
	b.must(wire.OpDBTables, d, &tables)
	if len(tables) != 2 || tables[0].Name != "odd ` name" || !tables[1].View {
		t.Fatalf("%+v", tables)
	}
	var r wire.DBResult
	b.must(wire.OpDBRows, wire.DBRows{Database: d, Table: "odd ` name", Sort: "id", Desc: true}, &r)
	if len(r.Rows) != 50 || !r.More || *r.Rows[0][0] != "120" || len(r.Schema) != 4 || !r.Schema[0].Key {
		t.Fatalf("%d %+v", len(r.Rows), r.Schema)
	}
	r = wire.DBResult{}
	b.must(wire.OpDBRows, wire.DBRows{Database: d, Table: "odd ` name", Offset: 100}, &r)
	if len(r.Rows) != 20 || r.More {
		t.Fatalf("last page: %d", len(r.Rows))
	}
	r = wire.DBResult{}
	b.must(wire.OpDBRows, wire.DBRows{Database: d, Table: "odd ` name", Column: "note", Find: "100% 7"}, &r)
	if len(r.Rows) != 11 { // 7 and 70 to 79
		t.Fatalf("found %d", len(r.Rows))
	}
	b.refused(wire.OpDBRows, wire.DBRows{Database: d, Table: "odd ` name", Sort: "id`; DROP TABLE x"}, "isn't there")
	r = wire.DBResult{}
	b.must(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "-- look\nSELECT count(*) AS n, NULL AS x FROM `odd `` name`;"}, &r)
	if *r.Rows[0][0] != "120" || r.Rows[0][1] != nil || r.Columns[0] != "n" {
		t.Fatalf("%+v", r)
	}
	b.refused(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "DELETE FROM v"}, "only read")
	b.refused(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "SELECT 1; DELETE FROM v"}, "")
	b.refused(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "ANALYZE DELETE FROM `odd `` name`"}, "only read")
	b.refused(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "SELECT * FROM neighbour.x"}, "denied")
	b.refused(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "SELECT 1 INTO OUTFILE '/tmp/x'"}, "denied")
	b.refused(wire.OpDBChange, wire.DBSQL{Database: d, SQL: "DROP DATABASE neighbour"}, "can't be run here")
	b.refused(wire.OpDBChange, wire.DBSQL{Database: d, SQL: "DROP DATABASE " + d.Name}, "can't be run here")
	b.refused(wire.OpDBChange, wire.DBSQL{Database: d, SQL: "DROP TABLE neighbour.x"}, "denied")
	r = wire.DBResult{}
	b.must(wire.OpDBQuery, wire.DBSQL{Database: d, SQL: "SELECT count(*) FROM `odd `` name`"}, &r)
	if *r.Rows[0][0] != "120" {
		t.Fatalf("something was deleted: %s", *r.Rows[0][0])
	}
}

func TestConfigBackup(t *testing.T) {
	b := newBox(t)
	b.sh("mkdir -p /etc/nginx/conf.d; echo '# mine' > /etc/nginx/conf.d/mine.conf")
	repo := boxRepo
	repo.URL += "-config"
	var res wire.BackupResult
	b.must(wire.OpConfigBackup, wire.ConfigBackup{Repo: repo, Keep: wire.Keep{Last: 1}}, &res)
	b.sh("echo '# changed' > /etc/nginx/conf.d/mine.conf")
	first := res.New.ID
	res = wire.BackupResult{}
	b.must(wire.OpConfigBackup, wire.ConfigBackup{Repo: repo, Keep: wire.Keep{Last: 1}}, &res)
	if len(res.Left) != 1 || res.New.ID == first {
		t.Fatalf("%+v", res)
	}
	var zip bytes.Buffer
	if err := b.a.dumpBackup(context.Background(), wire.BackupDump{SnapshotRef: wire.SnapshotRef{Repo: repo, Snapshot: res.New.ID}}, func(v any) error {
		zip.Write(v.(wire.Bytes).Data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile("/tmp/config.zip", zip.Bytes(), 0o600)
	list := b.sh("python3 -m zipfile -l /tmp/config.zip")
	for _, f := range []string{"etc/nginx/conf.d/mine.conf", "etc/ssh/sshd_config", "server-info/packages.txt", "etc/fstab"} {
		if !strings.Contains(list, f) {
			t.Errorf("%s isn't in the backup", f)
		}
	}
	if exists(b.a.file("server-info")) {
		t.Error("the package list was left behind")
	}
}

func TestGuard(t *testing.T) {
	b := newBox(t)
	g := wire.Guard{On: true, Jails: wire.GuardJails, MaxRetry: 4, FindMins: 10, BanMins: 60, Ignore: []string{"198.51.100.7"}}
	t.Log(b.must(wire.OpGuardApply, g, nil))
	log := func(ip, line string) {
		f, err := os.OpenFile("/var/log/nginx/iwos-app-blog.access.log", os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintf(f, line+"\n", ip, time.Now().Format("02/Jan/2006:15:04:05 -0700"))
	}
	for range 5 {
		log("203.0.113.9", `%s - - [%s] "POST /wp-login.php HTTP/1.1" 200 5000 "-" "curl"`)
		log("198.51.100.7", `%s - - [%s] "POST /wp-login.php HTTP/1.1" 200 5000 "-" "curl"`)
		log("203.0.113.10", `%s - - [%s] "GET /.env HTTP/1.1" 403 100 "-" "curl"`)
		log("203.0.113.11", `%s - - [%s] "GET /api/me HTTP/1.1" 401 100 "-" "curl"`)
		log("203.0.113.12", `%s - - [%s] "POST /wp-login.php HTTP/1.1" 302 100 "-" "curl"`)
		log("203.0.113.13", `%s - bob [%s] "GET / HTTP/1.1" 401 100 "-" "curl"`)
	}
	jail := func(n string) wire.Jail {
		var got wire.Guard
		b.must(wire.OpGuard, nil, &got)
		for _, j := range got.State {
			if j.Name == n {
				return j
			}
		}
		t.Fatalf("no jail %s in %+v", n, got.State)
		return wire.Jail{}
	}
	b.soon("bans", func() bool { return len(jail("iwos-web").Banned) == 2 && len(jail("iwos-scan").Banned) == 1 })
	time.Sleep(time.Second)
	all := b.sh("cat /etc/nginx/iwos/banned-*.conf | sort")
	if all != "deny 203.0.113.10;\ndeny 203.0.113.13;\ndeny 203.0.113.9;" {
		t.Fatal(all)
	}
	b.sh("nginx -t")
	b.must(wire.OpGuardBan, wire.GuardBan{Jail: "iwos-web", IP: "203.0.113.9"}, nil)
	b.must(wire.OpGuardBan, wire.GuardBan{Jail: "sshd", IP: "203.0.113.99", Ban: true}, nil)
	b.refused(wire.OpGuardBan, wire.GuardBan{Jail: "sshd; id", IP: "203.0.113.99", Ban: true}, "being watched")
	b.refused(wire.OpGuardBan, wire.GuardBan{Jail: "sshd", IP: "1.2.3.4; id", Ban: true}, "IP address")
	if len(jail("iwos-web").Banned) != 1 || !strings.Contains(b.sh("nft list ruleset"), "203.0.113.99") {
		t.Fatal("ban or unban didn't work")
	}
	b.must(wire.OpGuardBan, wire.GuardBan{Jail: "sshd", IP: "203.0.113.99"}, nil)
}

// imap signs in and returns the answer to some commands.
func (b box) imap(user, pw string, cmds ...string) string {
	b.Helper()
	c, err := tls.Dial("tcp", "127.0.0.1:993", &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	r := bufio.NewReader(c)
	var out strings.Builder
	_, _ = r.ReadString('\n')
	for i, cmd := range append([]string{fmt.Sprintf("LOGIN %q %q", user, pw)}, cmds...) {
		fmt.Fprintf(c, "a%d %s\r\n", i, cmd)
		for {
			l, err := r.ReadString('\n')
			out.WriteString(l)
			if err != nil || strings.HasPrefix(l, fmt.Sprintf("a%d ", i)) {
				break
			}
		}
	}
	return out.String()
}

func send(user, pw, from, to, body string) error {
	c, err := smtp.Dial("127.0.0.1:587")
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.StartTLS(&tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1"}); err != nil {
		return err
	}
	if user != "" {
		if err := c.Auth(smtp.PlainAuth("", user, pw, "127.0.0.1")); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "From: <%s>\r\nTo: <%s>\r\nSubject: hello\r\nDate: %s\r\nMessage-ID: <%d@a.test>\r\n\r\n%s\r\n", from, to, time.Now().Format(time.RFC1123Z), time.Now().UnixNano(), body)
	return w.Close()
}

func TestMail(t *testing.T) {
	b := newBox(t)
	b.a.MailProbe = "127.0.0.1:1"
	cert, key := selfSigned("mail.a.test")
	b.sh("grep -q a.test /etc/hosts || echo '127.0.0.1 a.test b.test mail.a.test' >> /etc/hosts")
	m := wire.MailSetup{Server: &wire.MailServer{Host: "mail.a.test", Cert: cert, Key: key, Domains: []string{"a.test", "b.test"},
		Boxes:   []wire.Mailbox{{Address: "ann@a.test", Hash: mailHash("ann-pw"), QuotaMB: 100}, {Address: "bob@b.test", Hash: mailHash("bob-pw")}, {Address: "off@a.test"}},
		Aliases: []wire.MailAlias{{From: "info@a.test", To: []string{"ann@a.test", "bob@b.test"}}, {From: "@b.test", To: []string{"bob@b.test"}}}}}
	b.sh("systemctl stop postfix dovecot; rm -rf /var/vmail; mkdir -p /etc/postfix && echo 'myhostname = theirs' > /etc/postfix/main.cf")
	b.refused(wire.OpMailApply, m, "left alone")
	b.sh("rm /etc/postfix/main.cf")
	var ap wire.MailApplied
	t.Log(b.must(wire.OpMailApply, m, &ap))
	if !strings.HasPrefix(ap.DKIM["a.test"], "v=DKIM1; k=rsa; p=MII") || ap.DKIM["a.test"] == ap.DKIM["b.test"] {
		t.Fatalf("%+v", ap)
	}
	b.soon("mail services", func() bool {
		c, err := net.Dial("tcp", "127.0.0.1:11332")
		if err == nil {
			c.Close()
		}
		return err == nil
	})

	for _, x := range []struct{ user, pw, from, to, want string }{
		{"ann@a.test", "wrong", "ann@a.test", "bob@b.test", "535"},
		{"off@a.test", "", "off@a.test", "bob@b.test", "535"},
		{"ann@a.test", "ann-pw", "bob@b.test", "bob@b.test", "not owned"},
		{"", "", "ann@a.test", "bob@b.test", "denied"},
	} {
		if err := send(x.user, x.pw, x.from, x.to, "x"); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Fatalf("%+v: %v", x, err)
		}
	}
	// From outside, only mail for our own domains is taken.
	c, err := smtp.Dial("127.0.0.1:25")
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Mail("stranger@example.com")
	if err := c.Rcpt("nobody@a.test"); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("unknown mailbox: %v", err)
	}
	c.Close()
	ip := b.sh("hostname -I | cut -d' ' -f1")
	if c, err = smtp.Dial(ip + ":25"); err != nil {
		t.Fatal(err)
	}
	_ = c.Mail("stranger@example.com")
	if err := c.Rcpt("victim@example.org"); err == nil {
		t.Fatal("open relay")
	}
	c.Close()

	if err := send("ann@a.test", "ann-pw", "ann@a.test", "bob@b.test", "first mail"); err != nil {
		t.Fatal(err)
	}
	if err := send("ann@a.test", "ann-pw", "info@a.test", "anything@b.test", "as an alias"); err != nil {
		t.Fatal(err)
	}
	box := func(who, pw, folder string) string { return b.imap(who, pw, "SELECT "+folder, "FETCH 1:* BODY[]") }
	b.soon("mail", func() bool {
		in := box("bob@b.test", "bob-pw", "INBOX")
		return strings.Contains(in, "first mail") && strings.Contains(in, "as an alias")
	})
	if in := box("bob@b.test", "bob-pw", "INBOX"); !strings.Contains(in, "DKIM-Signature:") || !strings.Contains(in, "d=a.test; s=iwos") {
		t.Fatal("not signed:\n" + in)
	}
	// The standard test string for spam filters, delivered as if from outside.
	if c, err = smtp.Dial(ip + ":25"); err != nil {
		t.Fatal(err)
	}
	_ = c.Mail("spam@example.com")
	if err := c.Rcpt("ann@a.test"); err != nil {
		t.Fatal(err)
	}
	w, err := c.Data()
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(w, "Subject: win\r\n\r\nXJS*C4JDBQADN1.NSBN3*2IDNEN*GTUBE-STANDARD-ANTI-UBE-TEST-EMAIL*C.34X\r\n")
	if err := w.Close(); err == nil {
		t.Fatal("the spam test string was accepted")
	}

	var st wire.MailStatus
	b.must(wire.OpMailStatus, nil, &st)
	if len(st.Services) != 3 || st.Usage["bob@b.test"] == 0 || st.Port25 {
		t.Fatalf("%+v", st)
	}
	for _, s := range st.Services {
		t.Logf("%s %s %d MB", s.Name, s.Active, s.Memory>>20)
	}

	// --- a mail that can't leave waits in the queue, where it can be deleted
	b.sh("ip route replace unreachable 192.0.2.1")
	if err := send("ann@a.test", "ann-pw", "ann@a.test", "x@[192.0.2.1]", "stuck"); err != nil {
		t.Fatal(err)
	}
	b.soon("queue", func() bool {
		_, _ = b.call(wire.OpMailStatus, nil, &st)
		return len(st.Queue) > 0 && st.Queue[0].Reason != ""
	})
	b.must(wire.OpMailQueue, wire.MailQueue{Action: "retry"}, nil)
	b.must(wire.OpMailQueue, wire.MailQueue{Action: "delete", ID: st.Queue[0].ID}, nil)
	b.refused(wire.OpMailQueue, wire.MailQueue{Action: "delete", ID: "ALL"}, "queued")

	// --- backup, delete a mailbox, and both ways back
	var res wire.BackupResult
	repo := boxRepo
	repo.URL += "-mail"
	b.must(wire.OpMailBackup, wire.MailBackup{Repo: repo, Keep: wire.Keep{Last: 2}}, &res)
	boxes := m.Server.Boxes
	m.Server.Boxes = boxes[:1]
	m.Server.Aliases = nil
	b.must(wire.OpMailApply, m, nil)
	if exists(boxDir("bob@b.test")) || trashedBox("bob@b.test") == "" {
		t.Fatal("deleted mailbox isn't in the trash")
	}
	m.Server.Boxes = boxes
	b.must(wire.OpMailApply, m, nil)
	if !strings.Contains(box("bob@b.test", "bob-pw", "INBOX"), "first mail") {
		t.Fatal("mail didn't come back from the trash")
	}
	b.imap("bob@b.test", "bob-pw", "SELECT INBOX", `STORE 1:* +FLAGS (\Deleted)`, "EXPUNGE")
	if strings.Contains(box("bob@b.test", "bob-pw", "INBOX"), "first mail") {
		t.Fatal("not expunged")
	}
	b.must(wire.OpMailRestore, wire.MailRestore{Repo: repo, Snapshot: res.New.ID, Address: "bob@b.test"}, nil)
	if !strings.Contains(box("bob@b.test", "bob-pw", "INBOX"), "first mail") {
		t.Fatal("mail didn't come back from the backup")
	}

	// --- the firewall and fail2ban notice the mail server
	if exists("/usr/sbin/ufw") {
		if r := b.sh("ufw show added"); !strings.Contains(r, "iwos-mail") {
			t.Fatal(r)
		}
	}
	if active(context.Background(), "fail2ban") && !strings.Contains(b.sh("fail2ban-client status"), "dovecot") {
		t.Fatal("mail logins aren't watched")
	}
	_ = filepath.Join
}

// A server that runs CyberPanel with OpenLiteSpeed, plus a PM2 app and a
// systemd app behind a hand-written nginx site. The files follow the formats
// those programs use; the programs themselves aren't here.
func TestExisting(t *testing.T) {
	b := newBox(t)
	b.sh(`mkdir -p /usr/local/CyberCP /usr/local/lsws/conf/vhosts/shop.example /home/shop.example/public_html/wp-includes /home/vmail/shop.example/{amy,ben} /var/www/api/.git /etc/nginx/sites-enabled
cat > /usr/local/lsws/conf/httpd_config.conf <<'X'
virtualHost shop.example {
  vhRoot                  /home/$VH_NAME
  configFile              $SERVER_ROOT/conf/vhosts/$VH_NAME/vhost.conf
}
listener SSL {
  address                 *:443
  map                     shop.example shop.example, www.shop.example
}
X
cat > /usr/local/lsws/conf/vhosts/shop.example/vhost.conf <<'X'
docRoot                   $VH_ROOT/public_html
vhDomain                  $VH_NAME
vhAliases                 www.$VH_NAME
extprocessor shop1234 {
  path                    /usr/local/lsws/lsphp81/bin/lsphp
}
X
echo "<?php \$wp_version = '6.8.1';" > /home/shop.example/public_html/wp-includes/version.php
printf '[remote "origin"]\n\turl = https://bob:tok3n@github.com/acme/api.git\n' > /var/www/api/.git/config; echo 'ref: refs/heads/main' > /var/www/api/.git/HEAD
cat > /etc/nginx/sites-enabled/api <<'X'
upstream api_up { server 127.0.0.1:3000; }
server { listen 80; server_name api.example www.api.example; return 301 https://$host$request_uri; } # it's a "quote"
server { listen 8443; server_name api.example; location / { proxy_pass http://api_up; } }
X
systemctl stop fake-pm2 fake-api 2>/dev/null; true
cat > /etc/systemd/system/fake-api.service <<'X'
[Service]
WorkingDirectory=/var/www/api
ExecStart=/usr/bin/python3 -m http.server 3100 --bind 127.0.0.1
X
cat > /root/pm2.sh <<'X'
(cd /var/www/api && name=api-main pm_cwd=/var/www/api pm_exec_path=/var/www/api/server.js SECRET=hush exec python3 -m http.server 3000 --bind 127.0.0.1) &
wait
X
systemctl daemon-reload && systemctl start fake-api && systemd-run -q --unit=fake-pm2 bash -c "exec -a 'PM2 v6.0.8: God Daemon (/root/.pm2)' bash /root/pm2.sh"; sleep 1.5; nginx -t`)
	defer b.sh("systemctl stop fake-pm2 fake-api; rm -rf /usr/local/CyberCP /usr/local/lsws /home/vmail /etc/nginx/sites-enabled/api /etc/systemd/system/fake-api.service /var/lib/iwos-agent/mode; nginx -t && systemctl reload nginx")

	state := "find /etc /usr/local /home /var/lib/iwos-agent /srv /opt -type f -printf '%p %s %T@\n' | sort | sha256sum; systemctl list-units --plain --no-legend --type=service | awk '{print $1,$3,$4}' | sort"
	before := b.sh(state)
	var s wire.Survey
	b.must(wire.OpSurvey, nil, &s)
	d, _ := json.MarshalIndent(s, "", " ")
	t.Logf("%s", d)
	if after := b.sh(state); after != before {
		t.Fatalf("looking changed something:\n%s\n---\n%s", before, after)
	}
	site := func(h string) wire.FoundSite {
		for _, x := range s.Sites {
			if x.Host == h {
				return x
			}
		}
		t.Fatal("not found: " + h)
		return wire.FoundSite{}
	}
	if x := site("shop.example"); x.Root != "/home/shop.example/public_html" || x.WordPress != "6.8.1" || x.PHP != "8.1" || len(x.Aliases) != 1 {
		t.Fatalf("%+v", x)
	}
	if x := site("api.example"); x.Proxy != "http://127.0.0.1:3000" || len(x.Aliases) != 1 {
		t.Fatalf("%+v", x)
	}
	apps := map[string]wire.FoundApp{}
	for _, x := range s.Apps {
		apps[x.Name] = x
	}
	if x := apps["api-main"]; x.Runner != "pm2" || len(x.Ports) != 1 || x.Ports[0] != 3000 || x.Repo != "https://github.com/acme/api.git" || x.Branch != "main" {
		t.Fatalf("%+v", x)
	}
	if x := apps["fake-api"]; x.Runner != "systemd" || len(x.Ports) != 1 || x.Dir != "/var/www/api" {
		t.Fatalf("%+v", x)
	}
	if s.Panel != "CyberPanel" || strings.Contains(string(d), "hush") || strings.Contains(string(d), "tok3n") || !existing(&s) {
		t.Fatal("wrong picture, or a secret in it")
	}

	// --- watch-only means every change is refused, whatever it is
	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeWatch}, nil)
	for _, op := range []string{wire.OpServiceAction, wire.OpAppProvision, wire.OpAppDeploy, wire.OpAppTrash, wire.OpSiteApply, wire.OpStackInstall, wire.OpDBCreate, wire.OpBackupRun, wire.OpSecurityApply, wire.OpGuardApply, wire.OpGuardBan, wire.OpMailApply, wire.OpMailQueue, wire.OpReboot, wire.OpFileWrite} {
		b.refused(op, map[string]any{}, "watch-only")
	}
	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeManage}, nil)
	spec := wire.AppSpec{Name: "blog", Kind: wire.KindWordPress, PHP: boxPHP, Port: 4200, MemoryMB: 512}
	b.refused(wire.OpSiteApply, wire.Site{Host: "www.api.example", Kind: "app", App: &spec}, "the panel didn't write")
}
