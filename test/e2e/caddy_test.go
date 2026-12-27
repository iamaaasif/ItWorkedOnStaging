//go:build e2e

package e2e

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The dashboard with a server where Caddy already serves a site.
func TestCaddy(t *testing.T) {
	const srv = "iwos-e2e-caddy"
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is needed on this machine; it is copied into the container")
	}
	node, _ = filepath.EvalSymlinks(node)
	docker(t, "build", "-q", "-t", "iwos-e2e", ".")
	boot(t, srv)
	sh := func(script string) string { t.Helper(); return in(t, srv, script) }
	sh(`exec >/tmp/caddy.log 2>&1; apt-get update -qq; systemctl disable --now nginx; DEBIAN_FRONTEND=noninteractive apt-get install -y -qq caddy
		printf '{\n\tlocal_certs\n}\nold.test {\n\treverse_proxy 127.0.0.1:3000\n}\n' > /etc/caddy/Caddyfile; cp /etc/caddy/Caddyfile /root/before
		mkdir -p /root/old && echo 'the old site' > /root/old/index.html
		systemd-run --unit=old-site python3 -m http.server -b 127.0.0.1 -d /root/old 3000; systemctl restart caddy; mkdir -p /opt/iwos/node`)
	page := func(host string) string {
		out, _ := exec.Command("docker", "exec", srv, "curl", "-sk", "--resolve", host+":443:127.0.0.1", "https://"+host+"/").Output()
		return string(out)
	}
	eventually(t, "the old site", func() bool { return page("old.test") == "the old site\n" })
	docker(t, "cp", filepath.Dir(filepath.Dir(node)), srv+":/opt/iwos/node/22")
	docker(t, "cp", "app", srv+":/root/app")
	sh(`cd /root/app && git init -q -b main && git config user.email t@example.com && git config user.name T && git add . && git commit -qm "First version"
		useradd -m git && git clone -q --bare /root/app /home/git/demo.git && mkdir -p /home/git/.ssh`)
	host := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", srv)
	e, _, _ := launch(t, host, srv, "NO_PROXY=127.0.0.1,localhost,"+host, "no_proxy=127.0.0.1,localhost,"+host)

	add := e.ok("POST", "/api/servers", map[string]string{"name": "caddy-1"})
	sid := add["id"].(string)
	sh(add["command"].(string))
	mode := func() any {
		h, _ := e.ok("GET", "/api/servers/"+sid, nil)["server"].(map[string]any)["hello"].(map[string]any)
		return h["mode"]
	}
	eventually(t, "the server to be watch-only", func() bool { return mode() == "watch" })
	pid := e.ok("POST", "/api/products", map[string]string{"name": "Demo"})["id"]
	app := map[string]any{"name": "demo", "productId": pid, "serverId": sid, "environment": "production", "domain": map[string]any{"host": "demo.test", "dns": "manual"},
		"spec": map[string]any{"node": "22", "repo": "git@127.0.0.1:demo.git", "branch": "main", "install": "npm ci", "build": "npm run build", "start": "npm start", "healthPath": "/health", "healthSecs": 20, "memoryMB": 256}}
	e.refused("POST", "/api/apps", app, "watch-only")
	e.confirm("server.manage", sid)
	eventually(t, "managing", func() bool { return mode() == "manage" })

	made := e.ok("POST", "/api/apps", app)
	if log := e.mustJob(made["job"]); !strings.Contains(log, "Caddy on the server gets the certificate") {
		t.Fatal(log)
	}
	url := "/api/apps/" + num(made["id"])
	key := e.ok("GET", url, nil)["app"].(map[string]any)["deployKey"].(string)
	sh("echo '" + key + "' > /home/git/.ssh/authorized_keys && chown -R git:git /home/git && chmod 700 /home/git/.ssh && chmod 600 /home/git/.ssh/authorized_keys")
	for range 2 {
		e.mustJob(e.ok("POST", url+"/deploy", map[string]any{}))
		eventually(t, "the app on its domain", func() bool { return strings.Contains(page("demo.test"), `"version":"1.0.0"`) })
	}
	if page("old.test") != "the old site\n" || sh("systemctl is-active nginx || true") != "inactive" {
		t.Fatal("what was there before has changed")
	}
	domain := e.ok("GET", "/api/domains", nil)["domains"].([]any)[0].(map[string]any)
	e.confirm("domain.remove", num(domain["id"]))
	eventually(t, "the Caddyfile from before", func() bool {
		return exec.Command("docker", "exec", srv, "cmp", "/root/before", "/etc/caddy/Caddyfile").Run() == nil
	})
	if page("old.test") != "the old site\n" {
		t.Fatal("the old site is gone")
	}
}
