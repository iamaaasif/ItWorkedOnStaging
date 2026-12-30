//go:build e2e

package e2e

import (
	"net/url"
	"os"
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
	if ca := os.Getenv("BOX_CA"); ca != "" { // a proxy's certificates, for networks that need them
		docker(t, "cp", "-q", ca+"/.", srv+":/usr/local/share/ca-certificates/")
		in(t, srv, "update-ca-certificates >/dev/null 2>&1")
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
	e.ownDatabases(host, srv, sid)
	e.around(host, srv, sid)
}

// ownDatabases backs up, changes and restores databases that the panel didn't
// make.
func (e *env) ownDatabases(host, srv, sid string) {
	e.Helper()
	t := e.T
	image, err := exec.Command("bash", "-c", "docker run --rm --entrypoint cat mongo:8.0 /usr/bin/mongod | docker exec -i "+srv+" sh -c 'cat > /usr/local/bin/mongod; chmod 755 /usr/local/bin/mongod'").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, image)
	}
	in(t, srv, `export DEBIAN_FRONTEND=noninteractive; (apt-get update; apt-get install -y mariadb-server postgresql) >/tmp/apt.log 2>&1 || { tail /tmp/apt.log; exit 1; }; systemctl start mariadb postgresql
useradd -r -M mongodb; mkdir -p /var/lib/mongodb; chown mongodb /var/lib/mongodb; systemd-run -q --unit=mongod -p User=mongodb /usr/local/bin/mongod --dbpath /var/lib/mongodb
mariadb -e "CREATE DATABASE blog; CREATE TABLE blog.posts(id int primary key, body text); INSERT INTO blog.posts VALUES (1,'a'),(2,'b'),(3,'c')"
cd /; runuser -u postgres -- psql -qX -c "CREATE ROLE app LOGIN" -c "CREATE DATABASE crm OWNER app"; runuser -u postgres -- psql -qX crm -c "SET ROLE app" -c "CREATE TABLE people(id int primary key)" -c "INSERT INTO people SELECT generate_series(1,9)"`)
	base := "/api/servers/" + sid + "/db"
	const my, pg, mongo = "mysql:/run/mysqld/mysqld.sock", "pg:/var/run/postgresql/.s.PGSQL.5432", "mongo:27017"
	eventually(t, "the databases", func() bool {
		n := 0
		for _, s := range e.list(base) {
			if s["problem"] == "" {
				n++
			}
		}
		return n == 3
	})
	own := func(container, name string) string {
		e.Helper()
		return num(e.ok("POST", base+"/own", map[string]string{"container": container, "name": name})["id"])
	}
	e.refused("POST", base+"/own", map[string]string{"container": my, "name": "nope"}, "isn't there")
	e.refused("POST", base+"/own", map[string]string{"container": mongo, "name": "admin"}, "MongoDB's own")
	blog, crm := own(my, "blog"), own(pg, "crm")
	if blog != own(my, "blog") || blog == crm {
		t.Fatal(blog, crm)
	}
	e.refusedPreview("db.sql", blog+":DELETE FROM posts", "backup destination")
	s3 := exec.Command("../../bin/helpers", host+":19030")
	if err := s3.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s3.Process.Kill(); _ = s3.Wait() })
	store := e.ok("POST", "/api/backups/stores", map[string]any{"name": "Main", "kind": "other", "endpoint": "http://" + host + ":19030", "bucket": "backups", "folder": "own", "keyId": "k", "secret": "s", "code": e.code()})["id"]

	points := func(id string) []any { e.Helper(); return e.ok("GET", "/api/backups?db="+id, nil)["points"].([]any) }
	count := func(container, name, table string) string {
		e.Helper()
		r := e.ok("POST", base+"/query?"+url.Values{"container": {container}, "name": {name}}.Encode(), map[string]string{"sql": "SELECT count(*) FROM " + table})
		return r["rows"].([]any)[0].([]any)[0].(string)
	}
	plan := map[string]any{"kind": "db", "appId": 1, "storeId": store, "every": "daily", "atHour": 3, "keep": map[string]int{"last": 3}}
	e.ok("PUT", "/api/backups/plan", plan)
	if l := e.ok("GET", "/api/backups", nil)["plans"].([]any); l[len(l)-1].(map[string]any)["name"] != "blog on old-1" && l[0].(map[string]any)["name"] != "blog on old-1" {
		t.Fatalf("%v", l)
	}
	e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"kind": "db", "appId": 1, "storeId": store}))
	first := num(points(blog)[0].(map[string]any)["id"])

	// A change shows what it hits, and is backed up first.
	pv := e.ok("POST", "/api/confirm", map[string]string{"kind": "db.sql", "target": blog + ":DELETE FROM posts WHERE id>1"})["preview"].(map[string]any)
	if pv["type"] != "DELETE posts" || !strings.HasPrefix(pv["goes"].([]any)[0].(string), "2 rows of posts") {
		t.Fatalf("%v", pv)
	}
	e.refused("POST", "/api/confirm", map[string]string{"kind": "db.sql", "target": blog + ":DELETE FROM mysql.user; DROP DATABASE blog"}, "one statement")
	e.refused("POST", "/api/confirm", map[string]string{"kind": "db.sql", "target": crm + ":COPY people TO PROGRAM 'id'"}, "INSERT, UPDATE")
	e.mustJob(e.confirm("db.sql", blog+":DELETE FROM posts WHERE id>1")["job"])
	e.mustJob(e.confirm("db.sql", crm+":UPDATE people SET id=id+100")["job"])
	if n := count(my, "blog", "posts"); n != "1" || len(points(blog)) != 2 || len(points(crm)) != 1 {
		t.Fatal(n)
	}
	if state, log := e.job(e.confirm("db.sql", blog+":DELETE FROM mysql.user")["job"]); state != "failed" || !strings.Contains(log, "reaches into mysql") {
		t.Fatal(state, log)
	}
	e.mustJob(e.confirm("db.restore", first)["job"])
	if n := count(my, "blog", "posts"); n != "3" {
		t.Fatal(n)
	}
	e.mustJob(e.confirm("db.restore", num(points(crm)[0].(map[string]any)["id"]))["job"])
	if n := count(pg, "crm", "people WHERE id<100"); n != "9" {
		t.Fatal(n)
	}
	copied := map[string]any{"backup": points(crm)[0].(map[string]any)["id"], "container": pg, "name": "crm copy"}
	e.mustJob(e.ok("POST", base+"/restore", copied))
	if n := count(pg, "crm copy", "people"); n != "9" {
		t.Fatal(n)
	}
	if state, log := e.job(e.ok("POST", base+"/restore", copied)); state != "failed" || !strings.Contains(log, "already a database") {
		t.Fatal(state, log)
	}
	copied["container"] = my
	if state, log := e.job(e.ok("POST", base+"/restore", copied)); state != "failed" || !strings.Contains(log, "another kind") {
		t.Fatal(state, log)
	}
	if c, b := e.req("GET", "/api/backups/"+first+"/download?part=files", nil); c != 200 || !strings.Contains(string(b), "INSERT INTO `posts`") {
		t.Fatal(c, string(b))
	}

	// MongoDB: a first document makes the database.
	in(t, srv, `python3 - <<'PY'
import socket,struct
def doc(*kv): b=b''.join(kv)+b'\0'; return struct.pack('<i',len(b)+4)+b
def s(k,v): return b'\x02'+k+b'\0'+struct.pack('<i',len(v)+1)+v+b'\0'
def d(k,v,t=b'\x03'): return t+k+b'\0'+v
def i(k,v): return b'\x10'+k+b'\0'+struct.pack('<i',v)
m=doc(s(b'insert',b'things'),d(b'documents',doc(d(b'0',doc(i(b'_id',1),s(b'name',b'x'))),d(b'1',doc(i(b'_id',2),s(b'name',b'y')))),b'\x04'),s(b'$db',b'shop'))
c=socket.create_connection(('127.0.0.1',27017)); c.sendall(struct.pack('<iiiii',21+len(m),1,0,2013,0)+b'\0'+m); c.recv(999)
PY`)
	shop := own(mongo, "shop")
	change := func(text string) string { return shop + ":" + text }
	pv = e.ok("POST", "/api/confirm", map[string]string{"kind": "db.mongo", "target": change(`{"table":"things","do":"delete","filter":"{\"name\": \"x\"}"}`)})["preview"].(map[string]any)
	if pv["type"] != "DELETE things" || pv["goes"].([]any)[0] != "1 document of things" {
		t.Fatalf("%v", pv)
	}
	e.refused("POST", "/api/confirm", map[string]string{"kind": "db.mongo", "target": change(`{"table":"things","do":"delete","filter":"{\"$where\": \"1\"}"}`)}, "JavaScript")
	e.mustJob(e.confirm("db.mongo", change(`{"table":"things","do":"drop"}`))["job"])
	at := url.Values{"container": {mongo}, "name": {"shop"}, "table": {"things"}}.Encode()
	e.refused("GET", base+"/rows?"+at, nil, "isn't there")
	full := num(points(shop)[0].(map[string]any)["id"]) // the newest will be the one before going back, which is empty
	e.mustJob(e.confirm("db.restore", full)["job"])
	if r := e.ok("GET", base+"/rows?"+at, nil)["rows"].([]any); len(r) != 2 {
		t.Fatalf("%v", r)
	}
	if c, b := e.req("GET", "/api/backups/"+full+"/download?part=files", nil); c != 200 || !strings.Contains(string(b), "things.bson") {
		t.Fatal(c, len(b))
	}
}

func (e *env) refusedPreview(kind, target, want string) {
	e.Helper()
	p := e.ok("POST", "/api/confirm", map[string]string{"kind": kind, "target": target})
	if s, _ := p["preview"].(map[string]any)["block"].(string); !strings.Contains(s, want) {
		e.Fatalf("%s isn't blocked: %v", kind, p)
	}
}

// around tries what looks at a server without changing it: its files, how busy
// it was, its slow queries, and sites from outside.
func (e *env) around(host, srv, sid string) {
	e.Helper()
	t := e.T
	files := "/api/servers/" + sid + "/files"
	in(t, srv, `mkdir -p /srv/shop/img; echo 'hello from the shop' > /srv/shop/readme.txt; head -c 3000000 /dev/urandom > /srv/shop/img/big.bin; ln -sfn /etc/shadow /srv/shop/shadow`)
	at := func(kind, path string) string { return files + kind + "?" + url.Values{"path": {path}}.Encode() }
	if c, b := e.req("GET", at("", "/srv/shop"), nil); c != 200 || !strings.Contains(string(b), "readme.txt") {
		t.Fatal(c, string(b))
	}
	e.ok("POST", "/api/elevate", map[string]string{"code": e.code()})
	if c, b := e.req("GET", at("/read", "/srv/shop/readme.txt"), nil); c != 200 || !strings.Contains(string(b), "aGVsbG8gZnJvbSB0aGUgc2hvcAo=") {
		t.Fatal(c, string(b))
	}
	for _, p := range []string{"/srv/shop/shadow", "/etc/shadow", "/proc/1/environ", "/var/lib/iwos/../../../etc/shadow"} {
		for _, k := range []string{"/read", "/download"} {
			if c, b := e.req("GET", at(k, p), nil); c < 400 || strings.Contains(string(b), "root:") {
				t.Errorf("%s %s: %d %.80s", k, p, c, b)
			}
		}
	}
	if c, b := e.req("GET", at("/zip", "/srv/shop"), nil); c != 200 || len(b) < 3000000 || strings.Contains(string(b), "root:") || !strings.Contains(string(b), "readme.txt") {
		t.Fatal(c, len(b))
	}
	const pg = "pg:/var/run/postgresql/.s.PGSQL.5432"
	if v := e.ok("GET", "/api/servers/"+sid+"/db/slow?"+url.Values{"container": {pg}, "name": {"crm"}}.Encode(), nil); !strings.Contains(v["missing"].(string), "shared_preload_libraries") {
		t.Fatalf("%v", v)
	}
	if v := e.ok("GET", "/api/servers/"+sid+"/usage?range=day", nil); v["points"] == nil {
		t.Fatalf("%v", v)
	}
	in(t, srv, `mkdir -p /srv/site; echo 'All is well' > /srv/site/index.html; systemd-run -q --unit=site8099 -p WorkingDirectory=/srv/site python3 -m http.server 8099`)
	ip := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", srv)
	e.ok("POST", "/api/checks", map[string]any{"urls": []string{"http://" + ip + ":8099/"}, "every": 60, "want": "All is well"})
	state := func() map[string]any { return e.list("/api/checks")[0] }
	eventually(t, "the site to be up", func() bool { return state()["lastAt"].(float64) > 0 && state()["error"] == "" })
	in(t, srv, "systemctl stop site8099")
	e.ok("PUT", "/api/checks/1", map[string]any{"every": 60, "want": "All is well"}) // look at once
	eventually(t, "the site to fail", func() bool { return strings.Contains(state()["error"].(string), "refused") })
	e.hold()
}
