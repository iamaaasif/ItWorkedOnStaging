//go:build e2e

package e2e

import (
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The dashboard with a server that runs a Docker app from before the panel.
// test/docker.sh makes the server and starts this with it.
func TestDocker(t *testing.T) {
	const srv = "iwos-box-docker-24.04"
	if exec.Command("docker", "exec", srv, "docker", "inspect", "registry").Run() != nil {
		t.Skip("run it through test/docker.sh")
	}
	root, _ := filepath.Abs("../..")
	host := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", srv)
	s3 := exec.Command(root+"/bin/helpers", "0.0.0.0:19020")
	if err := s3.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s3.Process.Kill(); _ = s3.Wait() })
	e, _, _ := launch(t, host, srv, "NO_PROXY=127.0.0.1,localhost,"+host, "no_proxy=127.0.0.1,localhost,"+host)
	sh := func(script string) string { t.Helper(); return in(t, srv, script) }
	sh("systemctl disable --now iwos-agent 2>/dev/null; for p in blog site second; do docker ps -aq --filter label=com.docker.compose.project=$p | xargs -r docker rm -fv; done >/dev/null; rm -rf /var/lib/iwos-agent /srv/iwos/docker; bash /root/docker/start.sh 1.0 >/dev/null 2>&1")
	add := e.ok("POST", "/api/servers", map[string]string{"name": "docker-1"})
	sid := add["id"].(string)
	sh(add["command"].(string))
	server := func() map[string]any { return e.ok("GET", "/api/servers/"+sid, nil)["server"].(map[string]any) }
	eventually(t, "agent", func() bool { return server()["online"] == true })
	mode := func() any { return server()["hello"].(map[string]any)["mode"] }
	eventually(t, "the server to be watch-only", func() bool { return mode() == "watch" })

	// --- watch-only: all of it can be looked at, none of it changed
	base := "/api/servers/" + sid + "/docker"
	shop := base + "/shop"
	if l := e.ok("GET", base, nil)["list"].(map[string]any)["apps"].([]any); len(l) != 1 {
		t.Fatalf("%v", l)
	}
	info := e.ok("GET", shop, nil)["info"].(map[string]any)
	if info["version"] != "1.0" {
		t.Fatalf("%v", info)
	}
	env := e.ok("GET", shop+"/env", nil)
	if s := strings.Join(strs(env["keys"]), " "); s != "DB_PASSWORD DATABASE_URL GREETING" {
		t.Fatal(s)
	}
	if _, b := e.req("GET", shop+"/env", nil); strings.Contains(string(b), "it-is-secret") {
		t.Fatal("the names come with values")
	}
	e.refused("POST", shop+"/action", map[string]string{"action": "restart"}, "watch-only")
	e.refused("PUT", shop+"/env", map[string]any{"ifSum": env["sum"], "set": []any{map[string]string{"key": "A", "value": "b"}}}, "watch-only")
	e.refused("POST", base+"-install", nil, "watch-only")
	e.refused("POST", "/api/confirm", map[string]string{"kind": "docker.images", "target": sid}, "watch-only")
	if l := e.ok("GET", base+"-images", nil)["images"].([]any); len(l) < 3 {
		t.Fatalf("%v", l)
	}
	e.refused("POST", "/api/confirm", map[string]string{"kind": "docker.stop", "target": sid + ":shop:"}, "watch-only")
	// Its database can be read, and only read.
	sh(`docker exec shop-postgres-1 psql -U shop -d shop -c "CREATE TABLE IF NOT EXISTS looked_at(id int)"`)
	dbs := e.list(shop + "/db")
	if len(dbs) != 1 || dbs[0]["problem"] != "" {
		t.Fatalf("%v", dbs)
	}
	db := "?container=shop-postgres-1&name=shop"
	if l := e.list(shop + "/db/tables" + db); len(l) == 0 {
		t.Fatal("no tables")
	}
	if r := e.ok("POST", shop+"/db/query"+db, map[string]string{"sql": "SELECT 40+2 AS n"}); r["rows"].([]any)[0].([]any)[0] != "42" {
		t.Fatalf("%v", r)
	}
	e.refused("POST", shop+"/db/query"+db, map[string]string{"sql": "WITH x AS (CREATE TABLE y(z int)) SELECT 1"}, "syntax")
	e.refused("POST", shop+"/db/query"+db, map[string]string{"sql": "DROP TABLE orders"}, "only read")
	// One that wants a login gets it from the panel, once it has worked.
	sh(`docker rm -fv locked >/dev/null 2>&1; docker run -d --name locked mongo:3.6 --auth; for i in $(seq 30); do docker exec locked mongo admin --quiet --eval 'db.createUser({user:"ann",pwd:"ann-pw",roles:["root"]})' && break; sleep 1; done
docker exec locked mongo -u ann -p ann-pw --quiet --eval 'db.getSiblingDB("shop").orders.insertOne({code:"A1"})'`)
	defer sh("docker rm -fv locked")
	alone := base + "/-/db"
	find := func() map[string]any {
		t.Helper()
		for _, s := range e.list(alone) {
			if s["container"] == "locked" {
				return s
			}
		}
		t.Fatal("the container isn't there")
		return nil
	}
	if s := find(); s["locked"] != true || s["login"] != "" {
		t.Fatalf("%v", s)
	}
	login := map[string]string{"container": "locked", "user": "ann", "password": "wrong"}
	e.refused("PUT", alone+"/login", login, "wasn't saved")
	login["password"] = "ann-pw"
	e.ok("PUT", alone+"/login", login)
	if s := find(); s["locked"] != false || s["login"] != "ann" || s["databases"].([]any)[0].(map[string]any)["name"] != "shop" {
		t.Fatalf("%v", s)
	}
	db = "?container=locked&name=shop"
	if l := e.list(alone + "/tables" + db); len(l) != 1 || l[0]["name"] != "orders" {
		t.Fatalf("%v", l)
	}
	if r := e.ok("GET", alone+"/rows"+db+"&table=orders&filter="+url.QueryEscape(`{"code": "A1"}`), nil); len(r["rows"].([]any)) != 1 {
		t.Fatalf("%v", r)
	}
	if _, b := e.req("GET", "/api/audit", nil); strings.Contains(string(b), "ann-pw") || !strings.Contains(string(b), "saved the login of ann") {
		t.Fatal(string(b))
	}
	e.ok("DELETE", alone+"/login?container=locked", nil)
	if s := find(); s["locked"] != true {
		t.Fatalf("%v", s)
	}
	if l := e.list("/api/servers/" + sid + "/db"); len(l) != 0 { // what runs in Docker isn't listed twice
		t.Fatalf("%v", l)
	}
	// A copy of the env vars is allowed, for the same code that shows them.
	place := func(more map[string]any) map[string]any {
		m := map[string]any{"server": sid, "project": "shop", "pass": "correct horse battery"}
		maps.Copy(m, more)
		return m
	}
	original := sh("cat /opt/shop/.env")
	e.refused("POST", "/api/env/export", place(nil), "code")
	saved := e.ok("POST", "/api/env/export", place(map[string]any{"code": e.code()}))
	if b, _ := json.Marshal(saved); strings.Contains(string(b), "it-is-secret") {
		t.Fatal("the file shows a value")
	}
	opened := e.ok("POST", "/api/env/open", place(map[string]any{"file": saved}))
	e.refused("POST", "/api/confirm", map[string]any{"kind": "env.restore", "target": opened["target"]}, "watch-only")
	e.confirm("server.manage", sid)
	eventually(t, "managing", func() bool { return mode() == "manage" })

	// --- old images go, after a look at them
	sh(`docker rm -f odd 2>/dev/null; docker images -q odd | xargs -r docker rmi -f; for v in 1 2 3 4; do printf 'FROM scratch\nLABEL v=%s t=%s\n' $v $(date +%s) | docker build -q -t odd:$v - ; sleep 1; done; docker create --name odd odd:4 x`)
	defer sh("docker rm -f odd")
	b, _ := json.Marshal(e.ok("POST", "/api/confirm", map[string]string{"kind": "docker.images", "target": sid})["preview"])
	if s := string(b); !strings.Contains(s, "odd:1") || strings.Contains(s, "odd:2") || strings.Contains(s, "shop-api:1.0") {
		t.Fatal(s)
	}
	e.mustJob(e.confirm("docker.images", sid)["job"])
	if s := sh("docker images -q odd:1 | wc -l; docker images -q odd:2 | wc -l"); s != "0\n1" {
		t.Fatal(s)
	}

	// --- settings, deploys and going back
	e.refused("POST", shop+"/deploy", map[string]string{"version": "1.1"}, "settings")
	pid := e.ok("POST", "/api/products", map[string]string{"name": "Shop"})["id"]
	spec := info["suggest"].(map[string]any)
	spec["health"], spec["healthSecs"] = "http://example.com/", 15
	set := map[string]any{"productId": pid, "environment": "production", "spec": spec}
	e.refused("PUT", shop, set, "on the server itself")
	spec["health"] = "http://127.0.0.1:4000/health"
	id := e.ok("PUT", shop, set)["id"]
	e.refused("POST", shop+"/deploy", map[string]string{"version": "a b"}, "version")
	sh("docker rm -f shop-worker-1")
	missing := func() []string {
		return strs(e.ok("GET", shop, nil)["info"].(map[string]any)["missingServices"])
	}
	if got := missing(); len(got) != 1 || got[0] != "worker" {
		t.Fatalf("missing services before repair: %v", got)
	}
	e.mustJob(e.ok("POST", shop+"/deploy", map[string]string{"version": "1.1"}))
	if got := missing(); len(got) != 0 {
		t.Fatalf("missing services after repair: %v", got)
	}
	if st, log := e.job(e.ok("POST", shop+"/deploy", map[string]string{"version": "2.0-broken"})); st != "failed" || !strings.Contains(log, "answers 503") {
		t.Fatalf("%s: %s", st, log)
	}
	live := func() string { return sh("curl -sf 127.0.0.1:4000/") }
	if !strings.Contains(live(), `"version":"1.1"`) {
		t.Fatal(live())
	}

	// --- env vars: hidden, and a changed one reaches the app
	env = e.ok("GET", shop+"/env", nil)
	e.mustJob(e.ok("PUT", shop+"/env", map[string]any{"ifSum": env["sum"], "apply": true, "set": []any{map[string]string{"key": "GREETING", "value": "from the panel"}}}))
	sh("grep -q 'from the panel' /opt/shop/.env")
	opened = e.ok("POST", "/api/env/open", place(map[string]any{"file": saved}))
	e.mustJob(e.confirm("env.restore", opened["target"].(string))["job"])
	if now := sh("cat /opt/shop/.env"); now != original {
		t.Fatalf("the .env from the backup differs:\n%s\n---\n%s", now, original)
	}
	env = e.ok("GET", shop+"/env", nil)
	e.mustJob(e.ok("PUT", shop+"/env", map[string]any{"ifSum": env["sum"], "apply": true, "set": []any{map[string]string{"key": "GREETING", "value": "from the panel"}}}))
	if !strings.Contains(live(), "from the panel") {
		t.Fatal(live())
	}
	file := e.ok("GET", shop+"/file", nil)
	e.refused("PUT", shop+"/file", map[string]any{"text": file["text"].(string) + "\n", "ifSum": file["sum"]}, "2FA")

	// --- backup, a stop, and restoring over the live app
	store := map[string]any{"name": "Main", "kind": "other", "endpoint": "http://" + host + ":19020", "bucket": "backups", "folder": "docker", "keyId": "k", "secret": "s", "code": e.code()}
	storeID := e.ok("POST", "/api/backups/stores", store)["id"]
	sql := func(q string) string {
		return sh(`docker exec shop-postgres-1 psql -U shop -d shop -Atc "` + q + `"`)
	}
	sql("CREATE TABLE orders(id int); INSERT INTO orders VALUES (1),(2)")
	e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"kind": "docker", "appId": id, "storeId": storeID}))
	points := e.ok("GET", "/api/backups?docker="+num(id), nil)["points"].([]any)
	if len(points) != 1 {
		t.Fatalf("%v", points)
	}
	point := num(points[0].(map[string]any)["id"])
	sql("DELETE FROM orders")
	e.mustJob(e.confirm("docker.restore", point+":all")["job"])
	if n := sql("SELECT count(*) FROM orders"); n != "2" {
		t.Fatal(n + " orders came back")
	}
	if n := len(e.ok("GET", "/api/backups?docker="+num(id), nil)["points"].([]any)); n != 2 {
		t.Fatalf("%d backups, there should be one from before the restore too", n)
	}
	e.confirm("docker.stop", sid+":shop:shop-worker-1")
	if s := sh("docker inspect -f '{{.State.Status}}' shop-worker-1"); s != "exited" {
		t.Fatal(s)
	}
	e.ok("POST", shop+"/action", map[string]string{"action": "start", "target": "worker"})

	// --- a new app, and taking both away again
	made := map[string]any{"name": "second", "environment": "staging", "compose": "services:\n  web:\n    image: 127.0.0.1:5000/shop/shop-api:${TAG}\n    ports: ['127.0.0.1:4100:4000']\n"}
	e.refused("POST", base, made, "2FA")
	made["code"] = e.code()
	e.ok("POST", base, made)
	e.mustJob(e.ok("POST", base+"/second/deploy", map[string]string{"version": "1.2"}))
	sh("curl -sf 127.0.0.1:4100/ | grep 1.2")
	if os.Getenv("IWOS_KEEP") != "" {
		t.Logf("panel is up at %s, data in %s", e.base, e.data)
		for !exists(filepath.Join(e.data, "stop")) {
			time.Sleep(time.Second)
		}
	}
	// A panel-created app is removed by a background job. Wait for the
	// containers and settings to be removed before checking both apps.
	e.mustJob(e.confirm("docker.remove", sid+":second")["job"])
	if ids := sh("docker ps -aq --filter label=com.docker.compose.project=second"); ids != "" {
		t.Fatalf("second still has containers: %s", ids)
	}
	e.confirm("docker.remove", sid+":shop") // only its settings
	if !strings.Contains(live(), `"version":"1.1"`) {
		t.Fatal(live())
	}
	if n := len(e.list("/api/docker")); n != 0 {
		t.Fatalf("%d Docker apps still have settings", n)
	}
}

func strs(v any) (out []string) {
	l, _ := v.([]any)
	for _, s := range l {
		out = append(out, s.(string))
	}
	return
}
