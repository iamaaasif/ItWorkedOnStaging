//go:build e2e

// Package e2e drives the real panel and agent binaries against an Ubuntu 24.04
// container that runs systemd, sshd and nginx.
package e2e

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const box = "iwos-e2e-box"

type env struct {
	*testing.T
	base, cookie string
	secret       []byte
	data         string
	kill         func() // as a crash or a power cut would
}

func (e *env) sh(script string) string {
	e.Helper()
	out, err := exec.Command("docker", "exec", box, "bash", "-c", script).CombinedOutput()
	if err != nil {
		e.Fatalf("in container: %s\n%v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// code gives a 2FA code. Codes work once, and waiting for the next one each time
// would make this test minutes long, so it clears the memory of used ones. That
// they do work only once is covered by a unit test.
func (e *env) code() string {
	e.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.data, "panel.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		e.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE users SET totp_step=0"); err != nil {
		e.Fatal(err)
	}
	step := time.Now().Unix() / 30
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(step))
	m := hmac.New(sha1.New, e.secret)
	m.Write(b[:])
	s := m.Sum(nil)
	o := s[len(s)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(s[o:])&0x7fffffff)%1_000_000)
}

func (e *env) req(method, path string, in any) (int, []byte) {
	e.Helper()
	var body io.Reader
	switch v := in.(type) {
	case nil:
	case []byte:
		body = bytes.NewReader(v)
	default:
		b, _ := json.Marshal(v)
		body = bytes.NewReader(b)
	}
	r, _ := http.NewRequest(method, e.base+path, body)
	if e.cookie != "" {
		r.Header.Set("Cookie", e.cookie)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		e.Fatal(err)
	}
	defer res.Body.Close()
	for _, c := range res.Cookies() {
		e.cookie = c.Name + "=" + c.Value
	}
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

func (e *env) ok(method, path string, in any) map[string]any {
	e.Helper()
	code, b := e.req(method, path, in)
	if code != 200 {
		e.Fatalf("%s %s: %d %s", method, path, code, b)
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func (e *env) refused(method, path string, in any, want string) {
	e.Helper()
	code, b := e.req(method, path, in)
	if code < 400 || !strings.Contains(string(b), want) {
		e.Fatalf("%s %s should be refused with %q, got %d %s", method, path, want, code, b)
	}
}

// job follows a job to its end and returns its status and output.
func (e *env) job(j any) (string, string) {
	e.Helper()
	r, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/jobs/%v/stream", e.base, j.(map[string]any)["id"]), nil)
	r.Header.Set("Cookie", e.cookie)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		e.Fatal(err)
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	var log strings.Builder
	for ev := ""; sc.Scan(); {
		if v, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			ev = v
		}
		if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			log.WriteString(d + "\n")
			if ev == "end" {
				var j struct{ Status, Error string }
				_ = json.Unmarshal([]byte(d), &j)
				return j.Status, log.String()
			}
		}
	}
	e.Fatalf("job stream ended early:\n%s", log.String())
	return "", ""
}

func (e *env) mustJob(j any) string {
	e.Helper()
	st, log := e.job(j)
	if st != "ok" {
		e.Fatalf("job %s:\n%s", st, log)
	}
	return log
}

// confirm runs the two-step confirmation the way the UI does.
func (e *env) confirm(kind, target string) map[string]any {
	e.Helper()
	p := e.ok("POST", "/api/confirm", map[string]string{"kind": kind, "target": target})
	pv := p["preview"].(map[string]any)
	if p["token"] == "" {
		e.Fatalf("%s blocked: %v", kind, pv["block"])
	}
	e.refused("POST", "/api/confirm/run", map[string]any{"token": p["token"], "typed": "nope", "code": "000000"}, "doesn't match")
	in := map[string]any{"token": p["token"], "typed": pv["type"]}
	if pv["twoFA"] == true {
		e.refused("POST", "/api/confirm/run", in, "2FA code")
		in["code"] = e.code()
	}
	out := e.ok("POST", "/api/confirm/run", in)
	e.refused("POST", "/api/confirm/run", in, "expired")
	return out
}

// live asks the running app, through nginx's upstream, what it is.
func (e *env) live() map[string]any {
	e.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(e.sh("curl -fsS http://127.0.0.1:8088/")), &m); err != nil {
		e.Fatal(err)
	}
	return m
}

// hold keeps the panel up to look around in a browser, if IWOS_KEEP names a
// folder, until somebody creates a file named stop there.
func (e *env) hold() {
	if os.Getenv("IWOS_KEEP") == "" {
		return
	}
	e.Logf("panel is up at %s, data in %s", e.base, e.data)
	for !exists(filepath.Join(e.data, "stop")) {
		time.Sleep(time.Second)
	}
}

func eventually(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatal("timed out waiting for " + what)
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// launch starts the panel, creates its owner and signs in.
func launch(t *testing.T, host, server string, extra ...string) (e *env, start, stop func()) {
	t.Helper()
	root, _ := filepath.Abs("../..")
	data := os.Getenv("IWOS_KEEP")
	if data == "" {
		data = t.TempDir()
	}
	logFile, err := os.Create(filepath.Join(data, "panel.log"))
	if err != nil {
		t.Fatal(err)
	}
	e = &env{T: t, data: data, base: "http://127.0.0.1:18080"}
	up := func() bool {
		r, err := http.Get(e.base + "/healthz")
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	}
	var panel *exec.Cmd
	start = func() {
		panel = exec.Command(root + "/bin/iwos-panel")
		panel.Env = append(os.Environ(), "IWOS_DATA="+data, "IWOS_LISTEN=127.0.0.1:18080", "IWOS_AGENT_LISTEN=:18443", "IWOS_AGENT_HOST="+host,
			"IWOS_AGENT_DIR="+root+"/bin", "IWOS_TEST=1", "IWOS_ALLOW=127.0.0.1")
		panel.Env = append(panel.Env, extra...)
		panel.Stderr = logFile
		if err := panel.Start(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "panel", up)
	}
	e.kill = func() { _ = panel.Process.Kill(); _ = panel.Wait() }
	stop = func() { _ = panel.Process.Signal(os.Interrupt); _ = panel.Wait() }
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(logFile.Name())
			t.Logf("panel log:\n%s", b)
			out, _ := exec.Command("docker", "exec", server, "journalctl", "--no-pager", "-n", "60", "-u", "iwos-agent").CombinedOutput()
			t.Logf("agent log:\n%s", out)
		}
	})
	start()
	t.Cleanup(func() { stop() })

	// --- first run and sign-in
	b, _ := os.ReadFile(logFile.Name())
	m := regexp.MustCompile(`code=([0-9a-f]{24})`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no setup code in log:\n%s", b)
	}
	who := map[string]string{"token": string(m[1]), "email": "owner@example.com", "name": "Olive Owner", "password": "correct horse battery"}
	e.refused("POST", "/api/setup/begin", map[string]string{"token": "wrong", "email": "x@example.com"}, "setup code")
	sec := e.ok("POST", "/api/setup/begin", who)["secret"].(string)
	e.secret, _ = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(sec)
	who["code"] = e.code()
	e.ok("POST", "/api/setup", who)
	e.refused("POST", "/api/setup", who, "already set up")
	if os.Getenv("IWOS_KEEP") != "" {
		_ = os.WriteFile(filepath.Join(data, "totp"), []byte(sec), 0o600)
	}
	saved := e.cookie
	e.cookie = ""
	e.refused("GET", "/api/servers", nil, "Sign in")
	e.cookie = saved
	return e, start, stop
}

func TestEverything(t *testing.T) {
	docker(t, "build", "-q", "-t", "iwos-e2e", ".")
	_ = exec.Command("docker", "rm", "-f", box).Run()
	docker(t, "run", "-d", "--name", box, "--privileged", "--cgroupns=host", "-v", "/sys/fs/cgroup:/sys/fs/cgroup:rw", "--tmpfs", "/run", "--tmpfs", "/tmp", "iwos-e2e")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", box).Run() })
	host := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", box)

	e, start, stop := launch(t, host, box, "IWOS_DO_API="+fakeDO(t))

	// --- attach the server with the real install command
	add := e.ok("POST", "/api/servers", map[string]string{"name": "box-1"})
	sid, cmd := add["id"].(string), add["command"].(string)
	eventually(t, "systemd", func() bool {
		out, _ := exec.Command("docker", "exec", box, "systemctl", "is-active", "ssh", "nginx").Output()
		return strings.Count(string(out), "active") == 2 && !strings.Contains(string(out), "inactive")
	})
	t.Log(e.sh(cmd))
	if out, err := exec.Command("docker", "exec", box, "bash", "-c", "set -o pipefail; "+cmd).CombinedOutput(); err == nil {
		t.Fatalf("install token worked twice:\n%s", out)
	}
	server := func() map[string]any { return e.ok("GET", "/api/servers/"+sid, nil)["server"].(map[string]any) }
	eventually(t, "agent with metrics", func() bool { s := server(); return s["online"] == true && s["metrics"] != nil })
	t.Log("agent memory: ", e.sh("grep VmRSS /proc/$(pidof iwos-agent)/status"))

	// The agent port gives nothing to someone without a certificate.
	if out := e.sh("curl -sk -o /dev/null -w '%{http_code}' https://" + host + ":18443/link"); out != "403" {
		t.Fatalf("link without a certificate answered %s", out)
	}

	code, svc := e.req("GET", "/api/servers/"+sid+"/services", nil)
	if code != 200 || !strings.Contains(string(svc), "nginx.service") {
		t.Fatalf("services: %d %s", code, svc)
	}
	e.ok("POST", "/api/servers/"+sid+"/services", map[string]string{"name": "nginx.service", "action": "reload"})
	e.refused("POST", "/api/servers/"+sid+"/services", map[string]string{"name": "ssh.service", "action": "restart"}, "not a service")
	e.refused("POST", "/api/servers/"+sid+"/services", map[string]string{"name": "nginx.service", "action": "stop"}, "only restart")

	// --- product, app, private repo reached with the deploy key
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is needed on this machine; it is copied into the container")
	}
	nodeBin, _ = filepath.EvalSymlinks(nodeBin)
	e.sh("mkdir -p /opt/iwos/node")
	docker(t, "cp", filepath.Dir(filepath.Dir(nodeBin)), box+":/opt/iwos/node/22")
	docker(t, "cp", "app", box+":/root/app")
	e.sh(`cd /root/app && git init -q -b main && git config user.email t@example.com && git config user.name T && git add . && git commit -qm "First version"
		useradd -m git && git clone -q --bare /root/app /home/git/demo.git && mkdir -p /home/git/.ssh && git remote add origin /home/git/demo.git && git config --global --add safe.directory '*'
		printf 'server { listen 8088; location / { proxy_pass http://iwos_demo; proxy_http_version 1.1; proxy_set_header Connection ""; } }' > /root/site.conf`)

	pid := e.ok("POST", "/api/products", map[string]string{"name": "Demo product"})["id"].(float64)
	spec := map[string]any{"node": "22", "repo": "git@127.0.0.1:demo.git", "branch": "main", "install": "npm ci", "build": "npm run build", "start": "npm start", "healthPath": "/health", "healthSecs": 20, "memoryMB": 256}
	app := map[string]any{"name": "demo", "productId": pid, "serverId": sid, "environment": "production", "spec": spec}
	bad := map[string]any{"name": "demo", "productId": pid, "serverId": sid, "environment": "production", "spec": map[string]any{"node": "22", "repo": "--upload-pack=touch /tmp/x", "branch": "main", "start": "x", "healthSecs": 5, "memoryMB": 256}}
	e.refused("POST", "/api/apps", bad, "epository")
	made := e.ok("POST", "/api/apps", app)
	e.mustJob(made["job"])
	appURL := fmt.Sprintf("/api/apps/%v", made["id"])
	appID := fmt.Sprint(made["id"])

	e.ok("PUT", "/api/env", map[string]any{"product": pid, "env": "production", "set": []map[string]any{{"key": "GREETING", "value": `it's "quoted" $HOME \ ok`}}})
	e.ok("PUT", "/api/env", map[string]any{"app": made["id"], "set": []map[string]any{{"key": "API_TOKEN", "value": "s3cret-value", "secret": true}}})
	e.refused("PUT", "/api/env", map[string]any{"app": made["id"], "set": []map[string]any{{"key": "PORT", "value": "1"}}}, "set by the panel")

	// Without the key on the repo the first deploy has to fail cleanly.
	st, log := e.job(e.ok("POST", appURL+"/deploy", map[string]any{}))
	if st != "failed" || !strings.Contains(log, "Permission denied") {
		t.Fatalf("deploy without access: %s\n%s", st, log)
	}
	if out := e.sh("ls /srv/iwos/apps/demo/releases"); out != "" {
		t.Fatal("failed deploy left files: " + out)
	}
	key := e.ok("GET", appURL, nil)["app"].(map[string]any)["deployKey"].(string)
	e.sh("echo '" + key + "' > /home/git/.ssh/authorized_keys && chown -R git:git /home/git && chmod 700 /home/git/.ssh && chmod 600 /home/git/.ssh/authorized_keys")

	log = e.mustJob(e.ok("POST", appURL+"/deploy", map[string]any{}))
	if !strings.Contains(log, "First version") {
		t.Fatal("commit missing from log:\n" + log)
	}
	e.sh("cp /root/site.conf /etc/nginx/conf.d/site.conf && nginx -t && systemctl reload nginx")
	eventually(t, "site", func() bool {
		return exec.Command("docker", "exec", box, "curl", "-fsS", "http://127.0.0.1:8088/").Run() == nil
	})
	v := e.live()
	if v["version"] != "1.0.0" || v["greeting"] != `it's "quoted" $HOME \ ok` || v["token"] != "s3cret-value" || v["uid"].(float64) == 0 {
		t.Fatalf("app sees %v", v)
	}

	// --- second release while requests keep coming: none may fail
	e.sh(`cd /root/app && sed -i 's/"1.0.0"/"2.0.0"/' package.json package-lock.json && git commit -qam "Second version" && git push -q origin main`)
	done, failed, total := make(chan struct{}), atomic.Int64{}, atomic.Int64{}
	stopped := make(chan struct{})
	hammer := func(during func()) {
		done, stopped = make(chan struct{}), make(chan struct{})
		failed.Store(0)
		total.Store(0)
		go func() {
			defer close(stopped)
			for {
				select {
				case <-done:
					return
				default:
				}
				out, err := exec.Command("docker", "exec", box, "bash", "-c", `for i in $(seq 40); do curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8088/; done`).Output()
				if err != nil {
					failed.Add(1)
				}
				for _, c := range strings.Fields(string(out)) {
					total.Add(1)
					if c != "200" {
						failed.Add(1)
					}
				}
			}
		}()
		during()
		close(done)
		<-stopped
		t.Logf("%d requests during the change, %d failed", total.Load(), failed.Load())
		if failed.Load() > 0 || total.Load() == 0 {
			t.Fatal("the change was not free of downtime")
		}
	}
	hammer(func() { e.mustJob(e.ok("POST", appURL+"/deploy", map[string]any{})) })
	if v = e.live(); v["version"] != "2.0.0" {
		t.Fatalf("after second deploy: %v", v)
	}

	// --- a release that crashes never goes live
	e.ok("PUT", "/api/env", map[string]any{"app": made["id"], "set": []map[string]any{{"key": "CRASH", "value": "1"}}})
	st, log = e.job(e.ok("POST", appURL+"/deploy", map[string]any{}))
	if st != "failed" || !strings.Contains(log, "boom on purpose") {
		t.Fatalf("crashing deploy: %s\n%s", st, log)
	}
	if v = e.live(); v["version"] != "2.0.0" {
		t.Fatalf("a crashing release changed what is live: %v", v)
	}
	code, hist := e.req("GET", "/api/env/history?app="+appID, nil)
	var hs []struct {
		ID      int
		Changes string
	}
	_ = json.Unmarshal(hist, &hs)
	if code != 200 || len(hs) != 2 || strings.Contains(string(hist), "s3cret") {
		t.Fatalf("history: %s", hist)
	}
	e.ok("POST", "/api/env/rollback", map[string]any{"id": hs[0].ID})

	// --- rollback, and env vars applied without downtime
	hammer(func() { e.mustJob(e.ok("POST", appURL+"/rollback", map[string]any{"release": "r-0002"})) })
	if v = e.live(); v["version"] != "1.0.0" {
		t.Fatalf("after rollback: %v", v)
	}
	r := e.ok("PUT", "/api/env", map[string]any{"product": pid, "env": "production", "apply": true, "set": []map[string]any{{"key": "GREETING", "value": "line one\nline two"}}})
	e.mustJob(r["jobs"].([]any)[0])
	if v = e.live(); v["greeting"] != "line one\nline two" {
		t.Fatalf("after env change: %v", v)
	}

	// --- secrets
	code, vars := e.req("GET", "/api/env?app="+appID, nil)
	if code != 200 || strings.Contains(string(vars), "s3cret") {
		t.Fatalf("secret leaked: %s", vars)
	}
	e.refused("GET", "/api/env/reveal?app="+appID, nil, "2FA")
	e.ok("POST", "/api/elevate", map[string]string{"code": e.code()})
	if got := e.ok("GET", "/api/env/reveal?app="+appID, nil); got["API_TOKEN"] != "s3cret-value" {
		t.Fatalf("reveal: %v", got)
	}

	// --- files
	e.sh(`ln -s /etc /srv/iwos/apps/demo/shared/out; ln -s /etc/shadow /srv/iwos/apps/demo/shared/shadow; printf 'KEY=hidden-value\n' > /srv/iwos/apps/demo/shared/.env; ln -s .env /srv/iwos/apps/demo/shared/innocent.txt`)
	q := func(p string) string { return "?path=" + url.QueryEscape(p) }
	for _, p := range []string{"shared/out/passwd", "shared/shadow", "../../../etc/passwd", ".trash"} {
		if code, b := e.req("GET", appURL+"/file"+q(p), nil); code == 200 {
			t.Fatalf("read %s: %s", p, b)
		}
	}
	for _, p := range []string{"shared/.env", "shared/innocent.txt"} {
		f := e.ok("GET", appURL+"/file"+q(p), nil)
		text, _ := base64.StdEncoding.DecodeString(f["data"].(string))
		if f["masked"] != true || strings.Contains(string(text), "hidden") {
			t.Fatalf("%s not masked: %s", p, text)
		}
	}
	e.ok("GET", appURL+"/files"+q("current"), nil)
	e.ok("PUT", appURL+"/file", map[string]any{"path": "shared/notes.txt", "text": "one\n", "create": true})
	f := e.ok("GET", appURL+"/file"+q("shared/notes.txt"), nil)
	e.ok("PUT", appURL+"/file", map[string]any{"path": "shared/notes.txt", "text": "two needle\n", "ifSum": f["sum"]})
	e.refused("PUT", appURL+"/file", map[string]any{"path": "shared/notes.txt", "text": "three\n", "ifSum": f["sum"]}, "changed on the server")
	e.refused("PUT", appURL+"/file", map[string]any{"path": "current/server.js", "text": "x"}, "only files inside shared")
	e.refused("PUT", appURL+"/file", map[string]any{"path": "shared/.env", "text": "x"}, "only files inside shared")
	big := bytes.Repeat([]byte("0123456789abcdef"), 100_000) // several pieces
	e.ok("POST", appURL+"/upload"+q("shared/big.bin"), big)
	if _, got := e.req("GET", appURL+"/download"+q("shared/big.bin"), nil); !bytes.Equal(got, big) {
		t.Fatalf("download differs: %d of %d bytes", len(got), len(big))
	}
	if own := e.sh("stat -c %U /srv/iwos/apps/demo/shared/big.bin"); own != "iwos-demo" {
		t.Fatal("upload owned by " + own)
	}
	if _, hits := e.req("GET", appURL+"/search?q=needle", nil); !strings.Contains(string(hits), "shared/notes.txt") {
		t.Fatalf("search: %s", hits)
	}
	e.confirm("file.delete", appID+":shared/notes.txt")
	_, tr := e.req("GET", appURL+"/trash", nil)
	var ts []struct{ ID, Path, Why string }
	_ = json.Unmarshal(tr, &ts)
	if len(ts) != 2 || ts[0].Why != "deleted" {
		t.Fatalf("trash: %s", tr)
	}
	e.ok("POST", appURL+"/trash/restore", map[string]string{"id": ts[0].ID})
	if got := e.sh("cat /srv/iwos/apps/demo/shared/notes.txt"); got != "two needle" {
		t.Fatal("restored: " + got)
	}

	// --- panel restart: the app doesn't notice and the agent comes back
	stop()
	e.live()
	start()
	eventually(t, "agent again", func() bool { return server()["online"] == true })

	// --- the server reboots: the app starts by itself
	docker(t, "restart", "-t", "20", box)
	eventually(t, "app after reboot", func() bool {
		return exec.Command("docker", "exec", box, "curl", "-fsS", "http://127.0.0.1:8088/").Run() == nil
	})
	eventually(t, "agent after reboot", func() bool { return server()["online"] == true })

	// --- DigitalOcean
	e.ok("PUT", "/api/do/token", map[string]string{"token": "good", "code": e.code()})
	d, _ := json.Marshal(e.ok("GET", "/api/do", nil))
	if !strings.Contains(string(d), "shop-web") || !strings.Contains(string(d), "shop-pg") || strings.Contains(string(d), "db-password") {
		t.Fatalf("do: %s", d)
	}
	e.ok("POST", "/api/do/apps/a-1/deploy", map[string]any{})
	e.ok("POST", "/api/do/apps/a-1/rollback", map[string]string{"deployment": "d-1"})
	e.refused("POST", "/api/do/apps/a-1/rollback", map[string]string{"deployment": "d-0"}, "too old")

	if os.Getenv("IWOS_KEEP") != "" { // hold everything up to look around
		e.hold()
		return
	}

	// --- protected things can't go; then the whole way out, and back
	if p := e.ok("POST", "/api/confirm", map[string]string{"kind": "app.delete", "target": appID}); p["token"] != "" {
		t.Fatal("a protected app could be deleted")
	}
	e.confirm("app.unprotect", appID)
	e.mustJob(e.confirm("app.delete", appID)["job"])
	if out, _ := exec.Command("docker", "exec", box, "curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "http://127.0.0.1:8088/").Output(); string(out) != "502" {
		t.Fatalf("deleted app still answers: %s", out)
	}
	e.mustJob(e.ok("POST", appURL+"/restore", map[string]any{}))
	if v = e.live(); v["version"] != "1.0.0" || v["token"] != "s3cret-value" {
		t.Fatalf("after restore: %v", v)
	}
	e.mustJob(e.confirm("app.delete", appID)["job"])
	e.confirm("server.unprotect", sid)
	e.confirm("server.remove", sid)
	time.Sleep(4 * time.Second)
	if out := e.sh("journalctl --no-pager -n 3 -u iwos-agent"); !strings.Contains(out, "403") {
		t.Fatalf("a removed server should be refused:\n%s", out)
	}
	e.refused("GET", "/api/servers/"+sid, nil, "doesn't exist")
	_, au := e.req("GET", "/api/audit", nil)
	for _, want := range []string{"server.remove", "app.delete", "env.reveal", "file.save"} {
		if !strings.Contains(string(au), want) {
			t.Fatalf("audit log lacks %s", want)
		}
	}
	if strings.Contains(string(au), "s3cret") {
		t.Fatal("audit log holds a secret")
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// fakeDO stands in for DigitalOcean's API and fails the test on any DELETE.
func fakeDO(t *testing.T) string {
	dep := func(id, phase string) map[string]any {
		return map[string]any{"id": id, "phase": phase, "cause": "commit 1234567 pushed to main", "created_at": "2026-12-20T10:00:00Z", "updated_at": "2026-12-20T10:05:00Z"}
	}
	app := map[string]any{"id": "a-1", "spec": map[string]any{"name": "shop-web"}, "live_url": "https://shop.example.com", "region": map[string]any{"slug": "nyc"}, "active_deployment": dep("d-2", "ACTIVE")}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			t.Errorf("the panel sent DELETE %s to DigitalOcean", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"message":"Unable to authenticate you"}`)
			return
		}
		var out any
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/apps":
			out = map[string]any{"apps": []any{app}}
		case "GET /v2/apps/a-1":
			out = map[string]any{"app": app}
		case "GET /v2/apps/a-1/deployments":
			out = map[string]any{"deployments": []any{dep("d-2", "ACTIVE"), dep("d-1", "SUPERSEDED")}}
		case "GET /v2/droplets":
			out = map[string]any{"droplets": []any{map[string]any{"id": 1, "name": "web-1", "status": "active", "memory": 4096, "vcpus": 2, "disk": 80, "region": map[string]any{"slug": "sgp1"}, "size": map[string]any{"price_monthly": 24}, "networks": map[string]any{"v4": []any{map[string]any{"ip_address": "203.0.113.10", "type": "public"}}}}}}
		case "GET /v2/databases":
			out = map[string]any{"databases": []any{map[string]any{"id": "db-1", "name": "shop-pg", "engine": "pg", "version": "16", "status": "online", "region": "nyc1", "size": "db-s-1vcpu-2gb", "num_nodes": 1, "connection": map[string]any{"password": "db-password"}}}}
		case "POST /v2/apps/a-1/deployments", "POST /v2/apps/a-1/rollback":
			out = map[string]any{"deployment": dep("d-3", "PENDING_BUILD")}
		case "POST /v2/apps/a-1/rollback/validate":
			var in struct {
				ID string `json:"deployment_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			out = map[string]any{"valid": in.ID == "d-1", "error": map[string]any{"message": "deployment is too old"}}
		default:
			w.WriteHeader(404)
			out = map[string]any{"message": "not found: " + r.Method + " " + r.URL.Path}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(s.Close)
	return s.URL
}
