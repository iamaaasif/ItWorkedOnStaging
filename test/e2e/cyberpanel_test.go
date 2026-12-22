//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The dashboard with a server that runs CyberPanel. The server is the container
// that test/cyberpanel.sh makes and starts this with.
func TestCyberPanel(t *testing.T) {
	const srv = "iwos-cyberpanel"
	if exec.Command("docker", "inspect", srv).Run() != nil {
		t.Skip("run it through test/cyberpanel.sh")
	}
	host := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", srv)
	e, _, _ := launch(t, host, srv)
	add := e.ok("POST", "/api/servers", map[string]string{"name": "old-web"})
	sid := add["id"].(string)
	in(t, srv, "systemctl disable --now iwos-agent 2>/dev/null; rm -rf /var/lib/iwos-agent /root/dns-ok; "+add["command"].(string))
	server := func() map[string]any { return e.ok("GET", "/api/servers/"+sid, nil)["server"].(map[string]any) }
	eventually(t, "agent", func() bool { return server()["online"] == true })
	if h := server()["hello"].(map[string]any); h["mode"] != "watch" || h["cyberPanel"] != true {
		t.Fatalf("%v", h)
	}
	base := "/api/servers/" + sid + "/cyberpanel"
	token := in(t, srv, "cat /root/token")
	if token == "" {
		token = "Hunter2-long"
	}

	// --- connecting takes a 2FA code, and stores nothing in the panel
	e.refused("GET", base+"/sites", nil, "isn't connected")
	e.refused("POST", base, map[string]string{"token": token, "code": "000000"}, "code")
	e.refused("POST", base, map[string]string{"token": "wrong", "code": e.code()}, "didn't accept")
	e.ok("POST", base, map[string]string{"token": token, "code": e.code()})
	if st := e.ok("GET", base, nil); st["connected"] != true {
		t.Fatalf("%v", st)
	}
	secret := strings.TrimPrefix(token, "Basic ")
	_ = filepath.WalkDir(e.data, func(p string, d os.DirEntry, err error) error {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), secret) {
			t.Errorf("the token is in %s", p)
		}
		return nil
	})

	// --- everything through the dashboard, on a server that stays watch-only
	site := map[string]any{"domain": "Shop.example.com", "package": "Default", "php": "8.3", "email": "owner@example.com"}
	e.refused("POST", base+"/sites", map[string]any{"domain": "shop.example.com;id", "package": "Default", "php": "8.3", "email": "owner@example.com"}, "domain")
	site["dns"] = true
	if st, log := e.job(e.ok("POST", base+"/sites", site)); st != "failed" || !strings.Contains(log, "Cloudflare") {
		t.Fatalf("%s: %s", st, log)
	}
	delete(site, "dns")
	log := e.mustJob(e.ok("POST", base+"/sites", site))
	if !strings.Contains(log, "successfully created") {
		t.Fatal(log)
	}
	e.mustJob(e.ok("POST", base+"/sites", map[string]any{"domain": "blog.example.com", "parent": "shop.example.com", "php": "8.3"}))
	if st, log := e.job(e.ok("POST", base+"/ssl", map[string]string{"domain": "shop.example.com"})); st != "failed" {
		t.Fatal(log)
	}
	in(t, srv, "touch /root/dns-ok")
	e.mustJob(e.ok("POST", base+"/ssl", map[string]string{"domain": "shop.example.com"}))
	e.ok("POST", base+"/boxes", map[string]string{"address": "Amy@shop.example.com", "password": "a good password"})
	e.ok("POST", base+"/boxes", map[string]string{"address": "ben@shop.example.com", "password": "a good password"})
	e.refused("POST", base+"/boxes", map[string]string{"address": "amy@shop.example.com", "password": "a good password"}, "already exists")
	e.ok("PUT", base+"/boxes", map[string]string{"address": "amy@shop.example.com", "password": "a new password"})
	e.refused("POST", "/api/servers/"+sid+"/stack", map[string]any{"nginx": true}, "watch-only")

	if dir := os.Getenv("IWOS_KEEP"); dir != "" { // look around in a browser until this file is there
		for !exists(filepath.Join(dir, "stop")) {
			time.Sleep(time.Second)
		}
		return
	}

	// --- deleting goes through the two steps and names the mailboxes that go
	e.confirm("cyberpanel.box", sid+":amy@shop.example.com")
	if l := e.list(base + "/boxes?domain=shop.example.com"); len(l) != 1 {
		t.Fatalf("%v", l)
	}
	goes := e.ok("POST", "/api/confirm", map[string]string{"kind": "cyberpanel.site", "target": sid + ":shop.example.com"})["preview"].(map[string]any)["goes"]
	if s, _ := goes.([]any); len(s) != 5 {
		t.Fatalf("%v", goes)
	}
	e.mustJob(e.confirm("cyberpanel.site", sid+":blog.example.com")["job"])
	e.mustJob(e.confirm("cyberpanel.site", sid+":shop.example.com")["job"])
	if l := e.ok("GET", base+"/sites", nil)["sites"].([]any); strings.Contains(strings.Join(names(l), " "), "shop.example.com") {
		t.Fatalf("%v", l)
	}
	e.ok("DELETE", base, nil)
	e.refused("GET", base+"/sites", nil, "isn't connected")
	if h := server()["hello"].(map[string]any); h["mode"] != "watch" {
		t.Fatal("it isn't watch-only any more")
	}
}

func names(l []any) (out []string) {
	for _, x := range l {
		out = append(out, x.(map[string]any)["domain"].(string))
	}
	return
}
