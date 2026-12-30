//go:build e2e

package e2e

import (
	"net/url"
	"os/exec"
	"strings"
	"testing"
)

// TestExisting takes over a server that ran things before the panel came.
func TestExisting(t *testing.T) {
	const srv = "iwos-e2e-existing"
	docker(t, "build", "-q", "-t", "iwos-e2e", ".")
	host := docker(t, "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}")
	boot(t, srv)
	if out, err := exec.Command("bash", "../node.sh", srv).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	docker(t, "cp", "-q", "../existing.sh", srv+":/root/")
	in(t, srv, "bash /root/existing.sh")
	e, _, _ := launch(t, host, srv)
	add := e.ok("POST", "/api/servers", map[string]string{"name": "old-1"})
	sid := add["id"].(string)
	in(t, srv, add["command"].(string))
	server := func() map[string]any { return e.ok("GET", "/api/servers/"+sid, nil)["server"].(map[string]any) }
	mode := func() any { return server()["hello"].(map[string]any)["mode"] }
	eventually(t, "the server to be watch-only", func() bool { return mode() == "watch" })

	// --- apps under PM2 and systemd
	running := "/api/servers/" + sid + "/running"
	app := func(name string) (map[string]any, string) {
		t.Helper()
		for _, x := range e.list(running) {
			if x["name"] == name {
				return x, "?" + url.Values{"runner": {x["runner"].(string)}, "home": {x["home"].(string)}, "name": {name}}.Encode()
			}
		}
		t.Fatal("no " + name)
		return nil, ""
	}
	single, q := app("single")
	if single["state"] != "running" || single["spec"] != nil {
		t.Fatalf("%v", single)
	}
	e.refused("POST", running+"/action"+q, map[string]string{"action": "restart"}, "watch-only")
	e.refused("POST", "/api/confirm", map[string]string{"kind": "run.stop", "target": sid + q}, "watch-only")
	e.refused("POST", running+"/update"+q, nil, "watch-only")
	if c, b := e.req("GET", running+"/logs/zip"+q, nil); c != 200 || !strings.HasPrefix(string(b), "PK") {
		t.Fatal(c, string(b))
	}
	e.confirm("server.manage", sid)
	eventually(t, "managing", func() bool { return mode() == "manage" })
	e.ok("POST", running+"/action"+q, map[string]string{"action": "restart"})
	e.refused("POST", running+"/action"+q, map[string]string{"action": "stop"}, "Pick start")
	e.refused("POST", running+"/action"+q, map[string]string{"action": "reload"}, "cluster mode")
	e.confirm("run.stop", sid+q)
	if x, _ := app("single"); x["state"] != "stopped" {
		t.Fatalf("%v", x)
	}
	e.refusedPreview("run.stop", sid+q, "isn't running")
	e.ok("POST", running+"/action"+q, map[string]string{"action": "start"})
	e.confirm("run.logs", sid+q)
	if x, _ := app("single"); x["logBytes"].(float64) > 0 {
		t.Fatalf("%v", x)
	}
	_, site := app("oldsite")
	e.refusedPreview("run.logs", sid+site, "journal")

	e.refused("POST", running+"/update"+q, nil, "Save how")
	spec := map[string]any{"dir": "/home/ann/shop", "commands": []string{"echo hello from $USER", "false"}, "after": "restart", "health": "http://127.0.0.1:3402/", "healthSecs": 10}
	e.refused("PUT", running+q, map[string]any{"spec": spec, "code": "000000"}, "code")
	e.ok("PUT", running+q, map[string]any{"spec": spec, "code": e.code()})
	if state, log := e.job(e.ok("POST", running+"/update"+q, nil)); state != "failed" || !strings.Contains(log, "hello from ann") {
		t.Fatal(state, log)
	}
	spec["commands"] = []string{"echo done"}
	e.ok("PUT", running+q, map[string]any{"spec": spec, "code": e.code()})
	e.mustJob(e.ok("POST", running+"/update"+q, nil))
}

func (e *env) refusedPreview(kind, target, want string) {
	e.Helper()
	p := e.ok("POST", "/api/confirm", map[string]string{"kind": kind, "target": target})
	if s, _ := p["preview"].(map[string]any)["block"].(string); !strings.Contains(s, want) {
		e.Fatalf("%s isn't blocked: %v", kind, p)
	}
}
