//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const boxT = "iwos-e2e-trouble"

// TestTrouble breaks things in the middle of work. Whatever happens, what was
// live has to stay live, and the next try has to work without cleaning up by hand.
func TestTrouble(t *testing.T) {
	root, _ := filepath.Abs("../..")
	docker(t, "build", "-q", "-t", "iwos-e2e", ".")
	host := docker(t, "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}")
	boot(t, boxT)
	var s3 *exec.Cmd
	storage := func() {
		s3 = exec.Command(root+"/bin/helpers", "0.0.0.0:19010")
		if err := s3.Start(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "storage", func() bool {
			r, err := http.Get("http://127.0.0.1:19010/")
			if err == nil {
				r.Body.Close()
			}
			return err == nil
		})
	}
	noStorage := func() { _ = s3.Process.Kill(); _ = s3.Wait() }
	storage()
	t.Cleanup(noStorage)
	e, start, _ := launch(t, host, boxT, "NO_PROXY=127.0.0.1,localhost,"+host, "no_proxy=127.0.0.1,localhost,"+host)
	sh := func(script string) string { t.Helper(); return in(t, boxT, script) }

	add := e.ok("POST", "/api/servers", map[string]string{"name": "box"})
	sid := add["id"].(string)
	sh(add["command"].(string))
	online := func() bool {
		return e.ok("GET", "/api/servers/"+sid, nil)["server"].(map[string]any)["online"] == true
	}
	eventually(t, "agent", online)
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is needed on this machine; it is copied into the container")
	}
	nodeBin, _ = filepath.EvalSymlinks(nodeBin)
	sh("mkdir -p /opt/iwos/node")
	docker(t, "cp", filepath.Dir(filepath.Dir(nodeBin)), boxT+":/opt/iwos/node/22")
	docker(t, "cp", "app", boxT+":/root/app")
	sh(`cd /root/app && git init -q -b main && git config user.email t@example.com && git config user.name T && git add . && git commit -qm "First version"
		useradd -m git && git clone -q --bare /root/app /home/git/demo.git && mkdir -p /home/git/.ssh && git remote add origin /home/git/demo.git && git config --global --add safe.directory '*'
		printf 'server { listen 8088; location / { proxy_pass http://iwos_demo; } }' > /root/site.conf`)
	pid := e.ok("POST", "/api/products", map[string]string{"name": "Demo"})["id"]
	spec := map[string]any{"node": "22", "repo": "git@127.0.0.1:demo.git", "branch": "main", "install": "", "build": "npm run build && [ -z \"$SLOW\" ] || sleep 600", "start": "npm start", "healthPath": "/health", "healthSecs": 10, "memoryMB": 256}
	made := e.ok("POST", "/api/apps", map[string]any{"name": "demo", "productId": pid, "serverId": sid, "environment": "staging", "spec": spec})
	e.mustJob(made["job"])
	app := fmt.Sprintf("/api/apps/%v", made["id"])
	key := e.ok("GET", app, nil)["app"].(map[string]any)["deployKey"].(string)
	sh("echo '" + key + "' > /home/git/.ssh/authorized_keys && chown -R git:git /home/git && chmod 700 /home/git/.ssh && chmod 600 /home/git/.ssh/authorized_keys")
	setEnv := func(k, v string) {
		t.Helper()
		e.ok("PUT", "/api/env", map[string]any{"app": made["id"], "set": []map[string]any{{"key": k, "value": v}}})
	}
	unset := func(k string) {
		t.Helper()
		e.ok("PUT", "/api/env", map[string]any{"app": made["id"], "unset": []string{k}})
	}
	deploy := func() any { t.Helper(); return e.ok("POST", app+"/deploy", map[string]any{}) }
	change := func(to string) {
		t.Helper()
		sh(`cd /root/app && sed -i 's/"version": "[0-9.]*"/"version": "` + to + `"/' package.json && git commit -qam v` + to + ` && git push -q origin main && chown -R git:git /home/git`)
	}
	e.mustJob(deploy())
	sh("cp /root/site.conf /etc/nginx/conf.d/site.conf && systemctl reload nginx")
	live := func(want string) {
		t.Helper()
		eventually(t, "version "+want, func() bool {
			out, _ := exec.Command("docker", "exec", boxT, "curl", "-fsS", "http://127.0.0.1:8088/").Output()
			return strings.Contains(string(out), `"version":"`+want+`"`)
		})
	}
	building := func() {
		t.Helper()
		eventually(t, "a slow build", func() bool {
			return exec.Command("docker", "exec", boxT, "pgrep", "-f", "^sleep 600").Run() == nil
		})
	}
	tidy := func(releases string) {
		t.Helper()
		eventually(t, "no build left running", func() bool {
			return exec.Command("docker", "exec", boxT, "pgrep", "-f", "^sleep 600").Run() != nil
		})
		eventually(t, "releases "+releases, func() bool {
			out, _ := exec.Command("docker", "exec", boxT, "bash", "-c", "cd /srv/iwos/apps/demo/releases && ls | xargs").Output()
			return strings.TrimSpace(string(out)) == releases
		})
		if out := sh("ls /var/lib/iwos-agent/apps/demo"); strings.Contains(out, "deploying") || strings.Contains(out, "env-build") {
			t.Fatal("left behind: " + out)
		}
	}
	lastJob := func() map[string]any { t.Helper(); return e.list("/api/jobs")[0] }
	live("1.0.0")

	t.Log("--- the panel crashes during a build")
	setEnv("SLOW", "1")
	change("2.0.0")
	deploy()
	building()
	e.refused("POST", app+"/deploy", map[string]any{}, "")
	e.kill()
	live("1.0.0")
	start()
	if j := lastJob(); j["status"] != "interrupted" {
		t.Fatalf("job after a crash: %v", j)
	}
	eventually(t, "agent again", online)
	tidy("r-0001")

	t.Log("--- the agent is killed during a build")
	j := deploy()
	building()
	agentPID := func() string { return sh("systemctl show --value -p MainPID iwos-agent") }
	before := agentPID()
	if before == "" || before == "0" {
		t.Fatal("the agent has no main process to kill")
	}
	// Leave the build running so recovery has to clean it up. Signalling the
	// whole unit can race with systemd as it removes the helper processes.
	sh("systemctl kill --kill-whom=main -s KILL iwos-agent")
	if st, log := e.job(j); st != "failed" {
		t.Fatalf("job after the agent died: %s\n%s", st, log)
	} else {
		t.Log(lastJob()["error"])
	}
	eventually(t, "a new agent process", func() bool {
		pid := agentPID()
		return pid != "" && pid != "0" && pid != before && online()
	})
	tidy("r-0001")
	live("1.0.0")

	t.Log("--- the network goes away during a build")
	j = deploy()
	building()
	sh("ip route add blackhole " + host + "/32")
	began := time.Now()
	st, _ := e.job(j)
	t.Logf("noticed after %.0fs: %s, %v", time.Since(began).Seconds(), st, lastJob()["error"])
	if st != "failed" {
		t.Fatal("the job should fail")
	}
	if online() {
		t.Fatal("still shown as online")
	}
	e.refused("POST", app+"/deploy", map[string]any{}, "offline")
	live("1.0.0")
	sh("ip route del blackhole " + host + "/32")
	for i := 0; !online() && i < 90; i++ {
		time.Sleep(time.Second)
	}
	eventually(t, "agent again", online)
	tidy("r-0001")

	t.Log("--- the server loses power during a build, and once more when all is quiet")
	deploy()
	building()
	docker(t, "kill", boxT)
	docker(t, "start", boxT)
	live("1.0.0")
	eventually(t, "agent again", online)
	tidy("r-0001")
	unset("SLOW")
	e.mustJob(deploy())
	live("2.0.0")
	docker(t, "kill", boxT)
	docker(t, "start", boxT)
	live("2.0.0")
	eventually(t, "agent again", online)

	t.Log("--- releases that don't work")
	good := sh("ls /srv/iwos/apps/demo/releases | xargs")
	fails := func(what string, change map[string]any, want string) {
		t.Helper()
		s := map[string]any{}
		for k, v := range spec {
			s[k] = v
		}
		for k, v := range change {
			s[k] = v
		}
		e.ok("PUT", app, s)
		st, log := e.job(deploy())
		if msg := fmt.Sprint(lastJob()["error"]); st != "failed" || !strings.Contains(log, want) {
			t.Fatalf("%s: %s %s\n%s", what, st, msg, log)
		} else {
			t.Logf("%s: %s", what, msg)
		}
		tidy(good)
		live("2.0.0")
	}
	fails("a branch that isn't there", map[string]any{"branch": "nope"}, "nope")
	fails("a repository that isn't there", map[string]any{"repo": "git@127.0.0.1:nothing.git"}, "nothing.git")
	fails("a build that fails", map[string]any{"build": "echo so close; exit 3"}, "so close")
	fails("an app that never listens", map[string]any{"start": "sleep 1000"}, "no answer")
	fails("an app that answers 500", map[string]any{"start": `exec node -e "require('http').createServer((q,r)=>{r.statusCode=500;r.end()}).listen(process.env.PORT,process.env.HOST)"`}, "500")
	fails("an app that needs too much memory", map[string]any{"start": `exec node -e "a=[];for(;;)a.push(Buffer.alloc(1e7,1))"`, "memoryMB": 128}, "")
	if msg := fmt.Sprint(lastJob()["error"]); !strings.Contains(msg, "ran out of memory. It may use 128 MB") {
		t.Fatal("not told that it is about memory: " + msg)
	}
	ports := sh("ss -ltnH | grep -o '127.0.0.1:[0-9]*' | sort -u | xargs")
	t.Log("ports: ", ports)
	e.ok("PUT", app, spec)

	t.Log("--- the port for the next release is taken")
	base := e.ok("GET", app, nil)["app"].(map[string]any)["spec"].(map[string]any)["port"].(float64)
	next := fmt.Sprintf("%.0f", base)
	if strings.Contains(ports, next) {
		next = fmt.Sprintf("%.0f", base+1)
	}
	sh("systemd-run -q --unit=squat python3 -m http.server -b 127.0.0.1 " + next + "; sleep 1")
	if st, log := e.job(deploy()); st != "failed" || !strings.Contains(log, "in use") {
		t.Fatalf("taken port: %s\n%s", st, log)
	}
	live("2.0.0")
	sh("systemctl stop squat")

	t.Log("--- the server's disk is full")
	sh(`systemctl stop iwos-agent; mkdir /small && mount -t tmpfs -o size=40m tmpfs /small && cp -a /srv/iwos/apps/demo /small/ && mount --bind /small/demo /srv/iwos/apps/demo && systemctl start iwos-agent`)
	eventually(t, "agent again", online)
	sh("dd if=/dev/zero of=/small/fill bs=1M 2>/dev/null || true")
	if st, log := e.job(deploy()); st != "failed" || !strings.Contains(strings.ToLower(log), "no space") {
		t.Fatalf("full disk: %s\n%s", st, log)
	}
	t.Log(lastJob()["error"])
	if code, b := e.req("PUT", app+"/file", map[string]any{"path": "shared/notes.txt", "text": strings.Repeat("x", 90000), "create": true}); code < 400 {
		t.Fatalf("wrote to a full disk: %s", b)
	} else {
		t.Logf("%d %s", code, b)
	}
	if out := sh("ls -A /srv/iwos/apps/demo/shared | grep -v '^\\.npm' | xargs"); strings.Contains(out, "notes") {
		t.Fatal("half a file was left: " + out)
	}
	live("2.0.0")
	sh("rm /small/fill")
	change("3.0.0")
	e.mustJob(deploy())
	live("3.0.0")
	sh("systemctl stop iwos-agent; rm -rf /small/keep; cp -a /small/demo /root/demo; umount /srv/iwos/apps/demo && rm -rf /srv/iwos/apps/demo && cp -a /root/demo /srv/iwos/apps/demo; systemctl restart 'iwos-demo@*'; systemctl start iwos-agent")
	eventually(t, "agent again", online)
	live("3.0.0")

	t.Log("--- backups while the storage is away")
	store := map[string]any{"name": "Main", "kind": "other", "endpoint": "http://" + host + ":19010", "bucket": "backups", "folder": "p", "keyId": "k", "secret": "s3-secret", "code": e.code()}
	storeID := e.ok("POST", "/api/backups/stores", store)["id"]
	run := func() any {
		t.Helper()
		return e.ok("POST", "/api/backups/run", map[string]any{"kind": "app", "appId": made["id"], "storeId": storeID})
	}
	e.mustJob(run())
	sh("head -c 60000000 /dev/urandom > /srv/iwos/apps/demo/shared/big.bin; chown iwos-demo: /srv/iwos/apps/demo/shared/big.bin")
	j = run()
	eventually(t, "upload", func() bool {
		return exec.Command("docker", "exec", boxT, "pgrep", "-f", "restic.* backup").Run() == nil
	})
	sh("pkill -KILL restic")
	if st, _ := e.job(j); st != "failed" {
		t.Fatal("a killed backup counts as done")
	}
	t.Log(lastJob()["error"])
	noStorage()
	began = time.Now()
	st, log := e.job(run())
	t.Logf("storage away: %s after %.0fs, %v", st, time.Since(began).Seconds(), lastJob())
	if st != "failed" || !strings.Contains(log, "storage didn't answer") {
		t.Fatal("a backup to nowhere counts as done")
	}
	live("3.0.0")
	storage()
	// This stand-in forgets everything when it stops, like a bucket someone emptied.
	st, log = e.job(run())
	t.Log("after the bucket was emptied: ", st, lastJob()["error"])
	if st != "ok" {
		t.Fatal(log)
	}

	t.Log("--- two things at once, and deleting during a deploy")
	setEnv("SLOW", "1")
	j = deploy()
	building()
	for _, k := range []string{"/restart", "/deploy"} {
		code, b := e.req("POST", app+k, map[string]any{})
		t.Logf("%s during a deploy: %d %s", k, code, b)
		if code < 400 {
			t.Fatalf("%s was accepted during a deploy", k)
		}
	}
	p := e.ok("POST", "/api/confirm", map[string]string{"kind": "app.delete", "target": fmt.Sprint(made["id"])})
	t.Logf("deleting during a deploy: %v", p)
	e.ok("POST", fmt.Sprintf("/api/jobs/%v/cancel", j.(map[string]any)["id"]), nil)
	if st, _ := e.job(j); st != "cancelled" {
		t.Fatal(st)
	}
	live("3.0.0")
	unset("SLOW")
	e.mustJob(deploy())
	tidyList := sh("ls /srv/iwos/apps/demo/releases | wc -l")
	t.Log("releases kept: ", tidyList)
}

// TestFullPanel fills the disk of the panel itself.
func TestFullPanel(t *testing.T) {
	dir := t.TempDir()
	if err := exec.Command("mount", "-t", "tmpfs", "-o", "size=30m", "tmpfs", dir).Run(); err != nil {
		t.Skip("needs root to mount a small disk")
	}
	t.Cleanup(func() { _ = exec.Command("umount", "-l", dir).Run() })
	t.Setenv("IWOS_KEEP", dir)
	e, start, _ := launch(t, "127.0.0.1", "none")
	e.ok("POST", "/api/products", map[string]string{"name": "Before"})
	fill := filepath.Join(dir, "fill")
	_ = exec.Command("dd", "if=/dev/zero", "of="+fill, "bs=64k").Run()
	failed := false
	for i := range 40 {
		code, b := e.req("POST", "/api/products", map[string]string{"name": fmt.Sprintf("Full %d %s", i, strings.Repeat("x", 40))})
		if code != 200 {
			t.Logf("full disk: %d %s", code, b)
			if failed = true; !strings.Contains(string(b), "disk of the panel") {
				t.Errorf("full disk: %d %s", code, b)
			}
			break
		}
	}
	if !failed {
		t.Log("the database never needed more room")
	}
	if code, _ := e.req("GET", "/api/products", nil); code != 200 {
		t.Fatalf("reading doesn't work on a full disk: %d", code)
	}
	e.kill()
	start() // starts even so
	if err := os.Remove(fill); err != nil {
		t.Fatal(err)
	}
	e.ok("POST", "/api/products", map[string]string{"name": "After"})
	if _, b := e.req("GET", "/api/products", nil); !strings.Contains(string(b), "Before") || !strings.Contains(string(b), "After") {
		t.Fatalf("lost data: %s", b)
	}
}
