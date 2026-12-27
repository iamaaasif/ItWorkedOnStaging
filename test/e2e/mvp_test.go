//go:build e2e

package e2e

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	_ "modernc.org/sqlite"
)

const (
	boxA = "iwos-e2e-a" // the server that gets destroyed
	boxB = "iwos-e2e-b" // the droplet the panel creates
	boxD = "iwos-e2e-db"
)

func in(t *testing.T, box, script string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", box, "bash", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("in %s: %s\n%v\n%s", box, script, err, out)
	}
	return strings.TrimSpace(string(out))
}

func boot(t *testing.T, box string, more ...string) (ip string) {
	t.Helper()
	_ = exec.Command("docker", "rm", "-f", box).Run()
	args := append([]string{"run", "-d", "--name", box, "--hostname", box, "--privileged", "--cgroupns=host", "-v", "/sys/fs/cgroup:/sys/fs/cgroup:rw", "--tmpfs", "/run"}, more...)
	docker(t, append(args, "iwos-e2e")...)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", box).Run() })
	eventually(t, "systemd", func() bool {
		out, _ := exec.Command("docker", "exec", box, "systemctl", "is-active", "ssh", "nginx").Output()
		return strings.Count(string(out), "active") == 2 && !strings.Contains(string(out), "inactive")
	})
	if dir := os.Getenv("BOX_CA"); dir != "" { // a proxy's certificates, for networks that need them
		files, _ := filepath.Glob(dir + "/*.crt")
		for _, f := range files {
			docker(t, "cp", "-q", f, box+":/usr/local/share/ca-certificates/")
		}
		in(t, box, "update-ca-certificates >/dev/null 2>&1")
	}
	return docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", box)
}

// doCloud stands in for a DigitalOcean account with two droplets' worth of room
// and two database clusters, which are real servers in boxD.
type doCloud struct {
	t        *testing.T
	mu       sync.Mutex
	droplets map[int]map[string]any
	ipB      string
	userData string
	rules    []any
	ca       string
	snaps    []any
	log      []string
}

var webApp = map[string]any{"id": "web-1", "spec": map[string]any{"name": "shop-web", "services": []any{map[string]any{"name": "api", "instance_size_slug": "apps-s-1vcpu-1gb", "instance_count": 2}}, "databases": []any{map[string]any{"name": "db", "cluster_name": "my-1", "engine": "MYSQL"}}},
	"live_url": "https://shop.example.test", "region": map[string]any{"slug": "sgp"}, "active_deployment": map[string]any{"id": "dep-1", "phase": "ACTIVE", "cause": "manual", "created_at": "2026-12-20T10:00:00Z"}}

func droplet(id int, name, ip string) map[string]any {
	return map[string]any{"id": id, "name": name, "status": "active", "vpc_uuid": "v1", "region": map[string]any{"slug": "sgp1"}, "size": map[string]any{"price_monthly": 6},
		"networks": map[string]any{"v4": []any{map[string]any{"ip_address": ip, "type": "public"}}}}
}

func (d *doCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/live/") { // log and console, at addresses with their own token
		if r.Header.Get("Authorization") != "" || r.URL.Query().Get("token") != "live-token" {
			d.t.Error("wrong login on a live address")
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		say := func(s string) {
			b, _ := json.Marshal(map[string]string{"data": s})
			_ = ws.Write(r.Context(), websocket.MessageText, b)
		}
		if r.URL.Path == "/live/log" {
			say("first li")
			say("ne\nsecond line\nunfinished")
			_ = ws.Close(websocket.StatusNormalClosure, "")
			return
		}
		say("$ ")
		for {
			_, b, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			say(string(b))
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if r.Method != "GET" {
		d.log = append(d.log, r.Method+" "+r.URL.Path)
	}
	cluster := func(id, engine string, port int) map[string]any {
		conn := map[string]any{"host": "db.test", "port": port, "user": "doadmin", "password": "admin-pass"}
		return map[string]any{"id": id, "name": id, "engine": engine, "status": "online", "private_network_uuid": "v1", "connection": conn, "private_connection": conn}
	}
	var out any
	name, _ := body["name"].(string)
	switch p := r.Method + " " + r.URL.Path; p {
	case "GET /v2/apps":
		out = map[string]any{"apps": []any{webApp}}
	case "GET /v2/apps/web-1":
		out = map[string]any{"app": webApp}
	case "GET /v2/apps/web-1/deployments":
		out = map[string]any{"deployments": []any{webApp["active_deployment"]}}
	case "GET /v2/apps/web-1/health":
		out = map[string]any{"app_health": map[string]any{"components": []any{map[string]any{"name": "api", "cpu_usage_percent": 12.5, "memory_usage_percent": 40, "replicas_desired": 2, "replicas_ready": 2, "state": "HEALTHY"}}}}
	case "GET /v2/apps/web-1/deployments/dep-1/logs":
		if r.URL.Query().Get("follow") != "true" {
			d.t.Error("follow wasn't asked for")
		}
		out = map[string]any{"live_url": "http://" + r.Host + "/live/log?token=live-token"}
	case "GET /v2/apps/web-1/components/api/exec":
		out = map[string]any{"url": "ws://" + r.Host + "/live/console?token=live-token"}
	case "GET /v2/databases/my-1/backups":
		out = map[string]any{"backups": []any{map[string]any{"created_at": "2026-12-21T03:00:00Z", "size_gigabytes": 0.4}}}
	case "GET /v2/droplets/7/backups":
		out = map[string]any{"backups": []any{map[string]any{"id": 77, "name": "weekly", "size_gigabytes": 3, "created_at": "2026-12-20T00:00:00Z"}}}
	case "GET /v2/databases":
		out = map[string]any{"databases": []any{cluster("my-1", "mysql", 3306), cluster("pg-1", "pg", 5432)}}
	case "GET /v2/databases/my-1":
		out = map[string]any{"database": cluster("my-1", "mysql", 3306)}
	case "GET /v2/databases/pg-1":
		out = map[string]any{"database": cluster("pg-1", "pg", 5432)}
	case "GET /v2/databases/my-1/firewall", "GET /v2/databases/pg-1/firewall":
		out = map[string]any{"rules": d.rules}
	case "PUT /v2/databases/my-1/firewall", "PUT /v2/databases/pg-1/firewall":
		d.rules = body["rules"].([]any)
	case "GET /v2/databases/my-1/ca", "GET /v2/databases/pg-1/ca":
		out = map[string]any{"ca": map[string]any{"certificate": base64.StdEncoding.EncodeToString([]byte(d.ca))}}
	case "GET /v2/databases/my-1/dbs", "GET /v2/databases/pg-1/dbs":
		out = map[string]any{"dbs": []any{map[string]any{"name": "defaultdb"}}}
	case "POST /v2/databases/my-1/users":
		in(d.t, boxD, fmt.Sprintf(`mariadb -e "CREATE USER '%[1]s'@'%%' IDENTIFIED BY 'AVNS_%[1]s'; GRANT ALL ON %[1]s.* TO '%[1]s'@'%%'"`, name))
		out = map[string]any{"user": map[string]any{"name": name, "password": "AVNS_" + name}}
	case "POST /v2/databases/my-1/dbs":
		in(d.t, boxD, "mariadb -e 'CREATE DATABASE "+name+"'")
	case "POST /v2/databases/pg-1/users":
		in(d.t, boxD, fmt.Sprintf(`su postgres -c "psql -c \"CREATE ROLE %[1]s LOGIN PASSWORD 'AVNS_%[1]s'\""`, name))
		out = map[string]any{"user": map[string]any{"name": name, "password": "AVNS_" + name}}
	case "POST /v2/databases/pg-1/dbs":
		in(d.t, boxD, `su postgres -c "psql -c 'CREATE DATABASE `+name+` OWNER doadmin'"`)
	case "GET /v2/droplets":
		l := []any{}
		for _, x := range d.droplets {
			l = append(l, x)
		}
		out = map[string]any{"droplets": l}
	case "POST /v2/droplets":
		d.userData = body["user_data"].(string)
		d.droplets[8] = droplet(8, name, d.ipB)
		out = map[string]any{"droplet": d.droplets[8]}
	case "GET /v2/sizes":
		out = map[string]any{"sizes": []any{map[string]any{"slug": "s-1vcpu-1gb", "price_monthly": 6, "available": true, "regions": []string{"sgp1"}}}}
	case "GET /v2/regions":
		out = map[string]any{"regions": []any{map[string]any{"slug": "sgp1", "name": "Singapore 1", "available": true}}}
	case "GET /v2/account/keys":
		out = map[string]any{"ssh_keys": []any{map[string]any{"id": 5, "name": "laptop"}}}
	case "POST /v2/droplets/7/actions":
		if body["type"] == "snapshot" {
			d.snaps = append(d.snaps, map[string]any{"id": 900 + len(d.snaps), "name": name, "size_gigabytes": 2.5, "created_at": "2026-12-22T00:00:00Z"})
		}
		out = map[string]any{"action": map[string]any{"id": 1, "status": "in-progress"}}
	case "GET /v2/droplets/7/actions/1":
		out = map[string]any{"action": map[string]any{"id": 1, "status": "completed"}}
	case "GET /v2/droplets/7/snapshots":
		out = map[string]any{"snapshots": d.snaps}
	case "DELETE /v2/droplets/7":
		delete(d.droplets, 7)
		docker(d.t, "rm", "-f", boxA)
		w.WriteHeader(204)
		return
	default:
		w.WriteHeader(404)
		out = map[string]any{"message": "not found: " + p}
	}
	_ = json.NewEncoder(w).Encode(out)
}

// sql changes the panel's database behind its back.
func (e *env) sql(t *testing.T, q string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.data, "panel.db")+"?_pragma=busy_timeout(5000)")
	if err == nil {
		_, err = db.Exec(q)
		db.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) list(path string) (l []map[string]any) {
	e.Helper()
	code, b := e.req("GET", path, nil)
	if code != 200 || json.Unmarshal(b, &l) != nil {
		e.Fatalf("%s: %d %s", path, code, b)
	}
	return
}

func num(v any) string { return fmt.Sprintf("%.0f", v) }

func TestMVP(t *testing.T) {
	root, _ := filepath.Abs("../..")
	docker(t, "build", "-q", "-t", "iwos-e2e", ".")
	host := docker(t, "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}")
	ipD := boot(t, boxD)
	hosts := []string{"--add-host", "db.test:" + ipD}
	ipA, ipB := boot(t, boxA, hosts...), boot(t, boxB, hosts...)
	for _, b := range []string{boxA, boxB} {
		in(t, b, "apt-get update -qq; systemd-run -q --unit=wp-files python3 -m http.server -b 127.0.0.1 -d /srv/wp 9100; echo IWOS_WP_BASE=http://127.0.0.1:9100 > /etc/default/iwos-agent")
	}
	// The managed clusters: MariaDB and PostgreSQL that only talk TLS.
	in(t, boxD, `set -e; exec >/tmp/db.log 2>&1; apt-get update -qq; DEBIAN_FRONTEND=noninteractive apt-get install -y -qq mariadb-server postgresql
		mkdir -p /etc/tls && cd /etc/tls
		openssl req -x509 -newkey rsa:2048 -nodes -keyout ca.key -out ca.pem -days 9 -subj /CN=cluster-ca
		openssl req -newkey rsa:2048 -nodes -keyout db.key -out db.csr -subj /CN=db.test
		printf 'subjectAltName=DNS:db.test' > ext; openssl x509 -req -in db.csr -CA ca.pem -CAkey ca.key -CAcreateserial -out db.pem -days 9 -extfile ext
		cp db.key pg.key; cp db.key my.key; chown postgres pg.key; chown mysql my.key; chmod 600 *.key
		printf '[mysqld]\nbind-address=0.0.0.0\nrequire_secure_transport=ON\nssl_cert=/etc/tls/db.pem\nssl_key=/etc/tls/my.key\nssl_ca=/etc/tls/ca.pem\n' > /etc/mysql/mariadb.conf.d/99-tls.cnf
		systemctl restart mariadb
		c=/etc/postgresql/16/main; printf "listen_addresses='*'\nssl=on\nssl_cert_file='/etc/tls/db.pem'\nssl_key_file='/etc/tls/pg.key'\n" >> $c/postgresql.conf; echo 'hostssl all all 0.0.0.0/0 scram-sha-256' >> $c/pg_hba.conf
		systemctl restart postgresql; su postgres -c "psql -c \"CREATE ROLE doadmin LOGIN CREATEDB CREATEROLE PASSWORD 'admin-pass'\""`)

	do := &doCloud{t: t, droplets: map[int]map[string]any{7: droplet(7, "box-a", ipA)}, ipB: ipB, ca: in(t, boxD, "cat /etc/tls/ca.pem"), rules: []any{map[string]any{"uuid": "u1", "type": "app", "value": "shop"}}}
	doSrv := httptest.NewServer(do)
	t.Cleanup(doSrv.Close)
	for _, args := range [][]string{{"0.0.0.0:19000"}, {"cloud", "127.0.0.1:19001", "127.0.0.1:19002", "127.0.0.1:19003", "mail.example.test"}} {
		c := exec.Command(root+"/bin/helpers", args...)
		c.Stderr = os.Stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	}
	fetch := func(c *http.Client, url string) (text string) {
		eventually(t, url, func() bool {
			r, err := c.Get(url)
			if err != nil {
				return false
			}
			defer r.Body.Close()
			b, _ := io.ReadAll(r.Body)
			text = string(b)
			return r.StatusCode == 200
		})
		return
	}
	acmeCert := fetch(http.DefaultClient, "http://127.0.0.1:19001/cert")
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(acmeCert))
	rootPEM := fetch(&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}, "https://127.0.0.1:19002/roots/0")
	bundle := os.Getenv("SSL_CERT_FILE")
	if bundle == "" {
		bundle = "/etc/ssl/certs/ca-certificates.crt"
	}
	trusted, _ := os.ReadFile(bundle)
	bundle = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bundle, append(trusted, "\n"+acmeCert...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{boxA, boxB} {
		in(t, b, "cat > /root/ca.pem <<'X'\n"+rootPEM+"\nX")
	}
	e, _, _ := launch(t, host, boxA, "IWOS_DO_API="+doSrv.URL, "IWOS_CF_API=http://127.0.0.1:19001", "IWOS_ACME_DIR=https://127.0.0.1:19002/dir", "SSL_CERT_FILE="+bundle, "IWOS_DNS=127.0.0.1:19003",
		"NO_PROXY=127.0.0.1,localhost,"+host, "no_proxy=127.0.0.1,localhost,"+host)

	add := e.ok("POST", "/api/servers", map[string]string{"name": "box-a"})
	sid := add["id"].(string)
	in(t, boxA, add["command"].(string))
	server := func(id string) map[string]any { return e.ok("GET", "/api/servers/"+id, nil)["server"].(map[string]any) }
	eventually(t, "agent", func() bool { return server(sid)["online"] == true })
	if m := server(sid)["hello"].(map[string]any)["mode"]; m != "manage" {
		t.Fatalf("a fresh server starts as %v", m)
	}

	// --- accounts
	e.refused("PUT", "/api/cloudflare/token", map[string]string{"token": "bad", "code": e.code()}, "Invalid API Token")
	e.ok("PUT", "/api/cloudflare/token", map[string]string{"token": "cf-good", "code": e.code()})
	e.ok("PUT", "/api/do/token", map[string]string{"token": "good", "code": e.code()})
	store := map[string]any{"name": "Main", "kind": "other", "endpoint": "http://" + host + ":19000", "bucket": "nope", "folder": "panel-1", "keyId": "k", "secret": "s3-secret"}
	store["code"] = e.code()
	e.refused("POST", "/api/backups/stores", store, "doesn't work")
	store["bucket"], store["code"] = "backups", e.code()
	storeID := e.ok("POST", "/api/backups/stores", store)["id"]
	e.refused("POST", "/api/backups/stores/"+num(storeID)+"/key", map[string]any{}, "2FA")
	key := e.ok("POST", "/api/backups/stores/"+num(storeID)+"/key", map[string]string{"code": e.code()})["key"].(string)
	if len(key) < 40 {
		t.Fatal("weak recovery key")
	}

	// --- WordPress on its own domain, with a certificate
	pid := e.ok("POST", "/api/products", map[string]string{"name": "Shop"})["id"]
	site := func(name, h string) map[string]any {
		return map[string]any{"name": name, "productId": pid, "serverId": sid, "environment": "staging", "spec": map[string]any{"kind": "wordpress", "php": "8.3"},
			"domain": map[string]any{"host": h, "dns": "auto"}, "database": "local", "wordpress": map[string]string{"title": "My shop", "user": "olive", "email": "o@example.com", "password": "correct horse battery"}}
	}
	bad := site("blog", "blog.example.test")
	bad["wordpress"].(map[string]string)["password"] = "short"
	e.refused("POST", "/api/apps", bad, "12 characters")
	made := e.ok("POST", "/api/apps", site("blog", "blog.example.test"))
	t.Log(e.mustJob(made["job"]))
	blog := num(made["id"])
	get := func(box, h, path string) string {
		t.Helper()
		return in(t, box, fmt.Sprintf("curl -sS --cacert /root/ca.pem --resolve %[1]s:443:127.0.0.1 -w ' [%%{http_code}]' https://%[1]s%[2]s", h, path))
	}
	if out := get(boxA, "blog.example.test", "/"); !strings.Contains(out, "My shop") || !strings.HasSuffix(out, "[200]") {
		t.Fatalf("site: %.500s", out)
	}
	records := func() string {
		b, _ := json.Marshal(e.ok("GET", "/api/cloudflare/z1/records", nil))
		return string(b)
	}
	if r := records(); !strings.Contains(r, ipA) || strings.Contains(r, "_acme-challenge") {
		t.Fatalf("records: %s", r)
	}

	// --- a name that is in use is left alone until that is confirmed
	d := e.ok("POST", "/api/domains", map[string]any{"host": "taken.example.test", "kind": "redirect", "redirect": "https://blog.example.test", "serverId": sid, "dns": "auto", "proxied": true})
	if st, _ := e.job(d); st != "failed" || !strings.Contains(records(), "198.51.100.9") {
		t.Fatalf("taking over a name: %s", records())
	}
	var taken, blogDomain string
	for _, x := range e.ok("GET", "/api/domains", nil)["domains"].([]any) {
		x := x.(map[string]any)
		if x["host"] == "taken.example.test" {
			taken = num(x["id"])
			if x["status"] != "conflict" {
				t.Fatalf("status %v", x["status"])
			}
		} else {
			blogDomain = num(x["id"])
		}
	}
	e.mustJob(e.confirm("domain.takeover", taken)["job"])
	if strings.Contains(records(), "198.51.100.9") || !strings.HasSuffix(get(boxA, "taken.example.test", "/"), "[301]") {
		t.Fatal("the name wasn't taken over")
	}
	e.confirm("domain.remove", taken)
	if strings.Contains(records(), "taken.example.test") {
		t.Fatal("the record is still there")
	}
	edit := map[string]any{"kind": "app", "appId": made["id"], "dns": "auto", "authUser": "guest", "authPass": "let me in"}
	e.mustJob(e.ok("PUT", "/api/domains/"+blogDomain, edit))
	if out := get(boxA, "blog.example.test", "/"); !strings.HasSuffix(out, "[401]") {
		t.Fatalf("password protection: %.300s", out)
	}
	delete(edit, "authUser")
	e.mustJob(e.ok("PUT", "/api/domains/"+blogDomain, edit))

	// --- databases in managed clusters
	for name, cluster := range map[string]string{"orders": "my-1", "stats": "pg-1"} {
		a := e.ok("POST", "/api/apps", map[string]any{"name": name, "productId": pid, "serverId": sid, "environment": "staging", "spec": map[string]any{"kind": "static"}, "database": cluster})
		t.Log(e.mustJob(a["job"]))
		e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"kind": "app", "appId": a["id"], "storeId": storeID}))
		if code, b := e.req("GET", "/api/env?app="+num(a["id"]), nil); code != 200 || !strings.Contains(string(b), "DB_CA") || strings.Contains(string(b), "AVNS_") {
			t.Fatalf("env: %s", b)
		}
	}
	do.mu.Lock()
	if len(do.rules) != 2 || do.rules[0].(map[string]any)["value"] != "shop" || do.rules[1].(map[string]any)["value"] != "7" {
		t.Fatalf("trusted sources: %v", do.rules)
	}
	do.mu.Unlock()

	// --- looking into databases: MariaDB here, MySQL and PostgreSQL in clusters
	appID := func(name string) string {
		for _, x := range e.list("/api/apps") {
			if x["name"] == name {
				return num(x["id"])
			}
		}
		t.Fatalf("no app %s", name)
		return ""
	}
	dbID := map[string]string{}
	for _, x := range e.list("/api/databases") {
		dbID[x["app"].(string)] = num(x["id"])
	}
	for app, make := range map[string]string{"blog": "", "orders": "CREATE TABLE things (id INT PRIMARY KEY, name VARCHAR(20))", "stats": "CREATE TABLE things (id INT PRIMARY KEY, name TEXT)"} {
		base := "/api/databases/" + dbID[app]
		if app == "blog" {
			if l := e.list(base + "/tables"); len(l) < 10 {
				t.Fatalf("tables of blog: %v", l)
			}
			if r := e.ok("GET", base+"/rows?table=wp_options&column=option_name&find=blogname", nil); len(r["rows"].([]any)) != 1 {
				t.Fatalf("rows: %v", r)
			}
			continue
		}
		e.mustJob(e.confirm("database.sql", dbID[app]+":"+make)["job"])
		log := e.mustJob(e.confirm("database.sql", dbID[app]+":INSERT INTO things VALUES (1,'one'),(2,'two')")["job"])
		if !strings.Contains(log, "Rows changed: 2") || !strings.Contains(log, `"step":"Upload"`) {
			t.Fatalf("change without a backup or a count:\n%s", log)
		}
		r := e.ok("GET", base+"/rows?table=things&sort=id&desc=1", nil)
		if b, _ := json.Marshal(r["rows"]); string(b) != `[["2","two"],["1","one"]]` {
			t.Fatalf("%s: %s", app, b)
		}
		if key := r["schema"].([]any)[0].(map[string]any)["key"]; key != true {
			t.Errorf("%s: the key isn't shown: %v", app, r["schema"])
		}
		e.refused("POST", base+"/query", map[string]string{"sql": "DELETE FROM things"}, "only read")
		e.refused("POST", base+"/query", map[string]string{"sql": "WITH x AS (SELECT 1) DELETE FROM things"}, "")
		e.refused("POST", base+"/query", map[string]string{"sql": "SELECT 1; DELETE FROM things"}, "")
		if app == "stats" {
			e.refused("POST", base+"/query", map[string]string{"sql": "WITH x AS (DELETE FROM things RETURNING *) SELECT * FROM x"}, "read-only")
			e.refused("POST", base+"/query", map[string]string{"sql": "EXPLAIN ANALYZE DELETE FROM things"}, "read-only")
		}
		// Dangerous statements say what goes, and are refused on a protected app.
		look := func(sql string) (typed, goes, block string) {
			pv := e.ok("POST", "/api/confirm", map[string]string{"kind": "database.sql", "target": dbID[app] + ":" + sql})["preview"].(map[string]any)
			return fmt.Sprint(pv["type"]), fmt.Sprint(pv["goes"]), fmt.Sprint(pv["block"])
		}
		e.refused("POST", "/api/confirm", map[string]string{"kind": "database.sql", "target": dbID[app] + ":DROP DATABASE x"}, "can't be run here")
		e.refused("POST", "/api/confirm", map[string]string{"kind": "database.sql", "target": dbID[app] + ":DELETE FROM things; DROP TABLE things"}, "one statement")
		protected := e.ok("GET", "/api/apps/"+appID(app), nil)["app"].(map[string]any)["protected"] == true
		if !protected {
			e.ok("POST", "/api/apps/"+appID(app)+"/protect", nil)
		}
		for _, sql := range []string{"DROP TABLE things", "TRUNCATE things", "DELETE FROM things WHERE id=1", "UPDATE things SET name='x'", "WITH x AS (SELECT 1) DELETE FROM things"} {
			if _, _, block := look(sql); !strings.Contains(block, "is protected") {
				t.Errorf("%s on a protected app: %q", sql, block)
			}
		}
		e.confirm("app.unprotect", appID(app))
		for sql, want := range map[string][2]string{
			"DROP TABLE things":                      {"DROP things", "The table things and its 2 rows"},
			"TRUNCATE things":                        {"TRUNCATE things", "ALL rows of things, 2 now"},
			"DELETE FROM things WHERE id=1":          {"DELETE things", "1 row of things"},
			"DELETE FROM things WHERE 1=1":           {"DELETE things", "ALL rows of things, 2 now"},
			"UPDATE things SET name='x' WHERE id>50": {"UPDATE things", "No rows of things"},
		} {
			if typed, goes, block := look(sql); typed != want[0] || !strings.Contains(goes, want[1]) || block != "" {
				t.Errorf("%s: %q %q %q", sql, typed, goes, block)
			}
		}
		e.mustJob(e.confirm("database.sql", dbID[app]+":INSERT INTO things VALUES (3,'three')")["job"])
		if log := e.mustJob(e.confirm("database.sql", dbID[app]+":DELETE FROM things WHERE id=3")["job"]); !strings.Contains(log, "Rows changed: 1") {
			t.Errorf("delete:\n%s", log)
		}
		if protected {
			e.ok("POST", "/api/apps/"+appID(app)+"/protect", nil)
		}
		if r := e.ok("POST", base+"/query", map[string]string{"sql": "SELECT count(*) AS n FROM things"}); fmt.Sprint(r["rows"]) != "[[2]]" {
			t.Fatalf("%s: %v", app, r)
		}
	}

	// --- App Platform and what DigitalOcean backs up itself
	eventually(t, "the health of the app", func() bool {
		b, _ := json.Marshal(e.ok("GET", "/api/do/apps/web-1", nil))
		return strings.Contains(string(b), `"state":"HEALTHY"`) && strings.Contains(string(b), "apps-s-1vcpu-1gb")
	})
	if b, _ := json.Marshal(e.ok("GET", "/api/do", nil)); !strings.Contains(string(b), `"cluster_name":"my-1"`) || !strings.Contains(string(b), "HEALTHY") || strings.Contains(string(b), "admin-pass") {
		t.Fatalf("list: %s", b)
	}
	if _, b := e.req("GET", "/api/do/apps/web-1/follow?type=RUN&deployment=dep-1", nil); !strings.Contains(string(b), `{"line":"first line"}`) || !strings.Contains(string(b), `{"line":"second line"}`) || !strings.Contains(string(b), `{"line":"unfinished"}`) || !strings.Contains(string(b), "event: end") {
		t.Fatalf("live log: %s", b)
	}
	consoleURL := e.base + "/api/do/apps/web-1/console?component=api"
	open := func(origin string) (*websocket.Conn, error) {
		h := http.Header{"Cookie": {e.cookie}}
		if origin != "" {
			h.Set("Origin", origin)
		}
		c, _, err := websocket.Dial(t.Context(), consoleURL, &websocket.DialOptions{HTTPHeader: h})
		return c, err
	}
	e.sql(t, "UPDATE sessions SET elevated_until=0")
	if _, err := open(""); err == nil {
		t.Fatal("a console without a 2FA code")
	}
	e.ok("POST", "/api/elevate", map[string]string{"code": e.code()})
	if _, err := open("https://evil.example"); err == nil {
		t.Fatal("another site can open a console")
	}
	ws, err := open(e.base)
	if err != nil {
		t.Fatal(err)
	}
	heard := ""
	_ = ws.Write(t.Context(), websocket.MessageText, []byte(`{"op":"evil","data":"x"}`))
	_ = ws.Write(t.Context(), websocket.MessageText, []byte(`{"op":"resize","width":90,"height":30}`))
	_ = ws.Write(t.Context(), websocket.MessageText, []byte(`{"op":"stdin","data":"ls\r"}`))
	for !strings.Contains(heard, `"ls\r"`) {
		_, b, err := ws.Read(t.Context())
		if err != nil {
			t.Fatalf("console: %v after %q", err, heard)
		}
		heard += string(b)
	}
	if !strings.HasPrefix(heard, "$ ") || !strings.Contains(heard, `"width":90`) || strings.Contains(heard, "evil") {
		t.Fatalf("console: %q", heard)
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")
	if r := e.ok("GET", "/api/do/databases/my-1", nil); len(r["backups"].([]any)) != 1 {
		t.Fatalf("cluster backups: %v", r)
	}
	if l := e.list("/api/servers/" + sid + "/snapshots"); len(l) != 1 || l[0]["backup"] != true || l[0]["id"] != "77" {
		t.Fatalf("droplet backups: %v", l)
	}
	e.ok("POST", "/api/products/"+num(pid)+"/links", map[string]any{"environment": "staging", "kind": "platform", "ref": "web-1", "on": true})
	e.ok("PUT", "/api/tags", map[string]any{"kind": "app", "ref": blog, "tags": []string{"demo"}})

	// --- a big file arrives in pieces, one of them twice
	big := bytes.Repeat([]byte("0123456789abcdef"), 5<<20/16)
	up := "/api/apps/" + blog + "/upload?path=shared/public/big.bin&upload=0123456789abcdef01234567"
	e.ok("POST", up+"&offset=0&more=1", big)
	e.ok("POST", up+"&offset=5242880&more=1", big)
	e.ok("POST", up+"&offset=5242880&more=1", big)
	e.ok("POST", up+"&offset=10485760", big[:100])
	if n := in(t, boxA, "stat -c %s /srv/iwos/apps/blog/shared/public/big.bin; rm /srv/iwos/apps/blog/shared/public/big.bin"); n != "10485860" {
		t.Fatalf("upload: %s bytes", n)
	}

	// --- the settings of the server
	e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"kind": "server", "serverId": sid, "storeId": storeID}))
	for _, x := range e.ok("GET", "/api/backups", nil)["points"].([]any) {
		if x := x.(map[string]any); x["kind"] == "server" {
			if code, b := e.req("GET", "/api/backups/"+num(x["id"])+"/download?part=files", nil); code != 200 || !bytes.Contains(b, []byte("etc/nginx/nginx.conf")) || x["name"] != "Settings of box-a" {
				t.Fatalf("settings download: %d %v", code, x["name"])
			}
		}
	}

	// --- backups: plan, run, damage, restore, copy, download
	e.ok("PUT", "/api/backups/plan", map[string]any{"kind": "app", "appId": made["id"], "storeId": storeID, "every": "daily", "atHour": 3, "keep": map[string]int{"last": 3, "daily": 7}})
	wp := func(box, app, args string) string {
		t.Helper()
		return in(t, box, fmt.Sprintf("cd /tmp; sudo -u iwos-%[1]s php8.3 /opt/iwos/wp-cli-2.12.0.phar --path=/srv/iwos/apps/%[1]s/shared/public %[2]s 2>/dev/null", app, args))
	}
	in(t, boxA, "chmod 644 /var/lib/iwos-agent/apps/blog/wp-secrets.php") // so wp-cli can be used from here
	wp(boxA, "blog", "post create --post_title='Before the backup' --post_status=publish")
	backups := func(app string) []any { return e.ok("GET", "/api/backups?app="+app, nil)["points"].([]any) }
	plan := e.ok("GET", "/api/backups", nil)["plans"].([]any)
	var planID any
	for _, x := range plan {
		if x := x.(map[string]any); x["kind"] == "app" {
			planID = x["id"]
		}
	}
	e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"id": planID}))
	pt := num(backups(blog)[0].(map[string]any)["id"])
	wp(boxA, "blog", "post create --post_title='After the backup' --post_status=publish")
	in(t, boxA, "echo hello > /srv/iwos/apps/blog/shared/public/new.txt")
	t.Log(e.mustJob(e.confirm("backup.restore", pt+":all")["job"]))
	in(t, boxA, "chmod 644 /var/lib/iwos-agent/apps/blog/wp-secrets.php")
	if out := wp(boxA, "blog", "post list --field=post_title"); !strings.Contains(out, "Before the backup") || strings.Contains(out, "After the backup") {
		t.Fatalf("restored posts: %s", out)
	}
	in(t, boxA, "! test -e /srv/iwos/apps/blog/shared/public/new.txt")
	if n := len(backups(blog)); n != 2 {
		t.Fatalf("no safety backup before the restore: %d", n)
	}
	cp := e.ok("POST", "/api/backups/"+pt+"/copy", map[string]any{"name": "blog-copy", "productId": pid, "serverId": sid, "environment": "staging", "domain": map[string]any{"host": "copy.example.test", "dns": "auto"}})
	t.Log(e.mustJob(cp["job"]))
	if out := get(boxA, "copy.example.test", "/"); !strings.Contains(out, "https://copy.example.test") || strings.Contains(out, "https://blog.example.test") {
		t.Fatalf("copy: %.500s", out)
	}
	if code, b := e.req("GET", "/api/backups/"+pt+"/download?part=blog", nil); code != 200 || !strings.Contains(string(b), "Before the backup") {
		t.Fatalf("SQL download: %d %.200s", code, b)
	}
	if code, b := e.req("GET", "/api/backups/"+pt+"/download?part=files", nil); code != 200 || !strings.HasPrefix(string(b), "PK") {
		t.Fatalf("zip download: %d", code)
	}
	if code, b := e.req("GET", "/api/apps/"+blog+"/zip?path=shared/public/wp-includes/images", nil); code != 200 || !strings.HasPrefix(string(b), "PK") {
		t.Fatalf("folder download: %d", code)
	}
	if code, b := e.req("GET", "/api/apps/"+blog+"/image?path=shared/public/wp-includes/images/blank.gif", nil); code != 200 || !strings.HasPrefix(string(b), "GIF8") {
		t.Fatalf("picture: %d %s", code, b)
	}
	e.refused("GET", "/api/apps/"+blog+"/image?path=shared/public/index.php", nil, "isn't a picture")
	e.mustJob(e.confirm("backup.delete", num(backups(blog)[1].(map[string]any)["id"]))["job"])
	if n := len(backups(blog)); n != 1 {
		t.Fatalf("%d backups after deleting one", n)
	}
	setGreeting := func(v string) {
		e.ok("PUT", "/api/env", map[string]any{"app": made["id"], "set": []map[string]any{{"key": "GREETING", "value": v}}})
	}
	setGreeting("then")
	e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"kind": "app", "appId": made["id"], "storeId": storeID}))
	withEnv := num(backups(blog)[0].(map[string]any)["id"])
	setGreeting("now")
	if j := e.confirm("env.restore", "backup:"+withEnv)["job"]; j != nil {
		e.mustJob(j)
	}
	if _, b := e.req("GET", "/api/env?app="+blog, nil); !strings.Contains(string(b), `"then"`) {
		t.Fatalf("env vars of the backup: %s", b)
	}
	eventually(t, "the panel's own backup", func() bool {
		for _, x := range e.ok("GET", "/api/backups", nil)["points"].([]any) {
			if x.(map[string]any)["kind"] == "panel" {
				return true
			}
		}
		return false
	})

	// --- mail
	e.mustJob(e.ok("PUT", "/api/servers/"+sid+"/mail", map[string]any{"host": "mail.example.test"}))
	e.mustJob(e.ok("POST", "/api/mail/domains", map[string]string{"serverId": sid, "domain": "example.test"}))
	e.mustJob(e.ok("POST", "/api/mail/boxes", map[string]any{"address": "olive@example.test", "password": "open sesame 1", "quotaMB": 100}))
	e.mustJob(e.ok("PUT", "/api/mail/aliases", map[string]any{"from": "info@example.test", "to": []string{"olive@example.test"}}))
	e.refused("POST", "/api/mail/dns", map[string]string{"domain": "example.test"}, "old.mail.test")
	if r := records(); !strings.Contains(r, "old.mail.test") || !strings.Contains(r, "v=spf1 include:_spf.google.com mx ip4:"+ipA+" ~all") || !strings.Contains(r, "iwos._domainkey") {
		t.Fatalf("mail records: %s", r)
	}
	e.mustJob(e.confirm("mail.takeover", "example.test")["job"])
	for _, c := range e.list("/api/mail/check?domain=example.test") {
		t.Log(c["what"], c["state"], c["text"])
		if c["state"] != "ok" && !strings.HasPrefix(c["what"].(string), "Way out") && !strings.HasPrefix(c["what"].(string), "Blocklist") {
			t.Errorf("mail check %v", c)
		}
	}
	in(t, boxA, `python3 - <<'X'
import smtplib,ssl
c=ssl.create_default_context(cafile='/root/ca.pem')
import socket
g=socket.getaddrinfo
socket.getaddrinfo=lambda h,*a,**k: g('127.0.0.1' if h=='mail.example.test' else h,*a,**k)
s=smtplib.SMTP_SSL('mail.example.test',465,context=c); s.login('olive@example.test','open sesame 1')
s.sendmail('olive@example.test','info@example.test','From: olive@example.test\r\nTo: info@example.test\r\nSubject: hi\r\n\r\nhello there')
X`)
	eventually(t, "the mail", func() bool {
		return exec.Command("docker", "exec", boxA, "bash", "-c", "grep -rq 'hello there' /var/vmail").Run() == nil
	})
	e.mustJob(e.ok("POST", "/api/backups/run", map[string]any{"kind": "mail", "serverId": sid, "storeId": storeID}))
	e.mustJob(e.confirm("mail.alias", "info@example.test")["job"])

	// --- protection and settings
	g := e.ok("GET", "/api/servers/"+sid+"/guard", nil)
	guard := map[string]any{"on": true, "jails": []string{"ssh", "web", "scan", "mail", "repeat"}, "maxRetry": 5, "findMins": 10, "banMins": 60, "ignore": []string{g["you"].(string)}}
	e.mustJob(e.ok("PUT", "/api/servers/"+sid+"/guard", guard))
	e.ok("POST", "/api/servers/"+sid+"/guard/ban", map[string]any{"jail": "ssh", "ip": "203.0.113.5", "ban": true})
	if b, _ := json.Marshal(e.ok("GET", "/api/servers/"+sid+"/guard", nil)); !strings.Contains(string(b), "203.0.113.5") {
		t.Fatalf("guard: %s", b)
	}
	e.ok("POST", "/api/servers/"+sid+"/guard/ban", map[string]any{"jail": "ssh", "ip": "203.0.113.5", "ban": false})
	sec := e.ok("GET", "/api/servers/"+sid+"/security", nil)
	sec["firewall"], sec["web"], sec["swapMB"] = true, "all", 0
	e.mustJob(e.ok("PUT", "/api/servers/"+sid+"/security", sec))
	if out := in(t, boxA, "ufw status"); !strings.Contains(out, "Status: active") {
		t.Fatal(out)
	}

	// --- watch-only
	e.refused("POST", "/api/servers/"+sid+"/watch", map[string]any{}, "already runs apps")
	e.ok("GET", "/api/servers/"+sid+"/survey", nil)

	// --- the agent replaces itself while everything keeps running
	t.Log(e.mustJob(e.ok("POST", "/api/servers/"+sid+"/update", map[string]any{})))
	eventually(t, "the new agent", func() bool { return server(sid)["online"] == true })
	in(t, boxA, "sleep 2; ! test -e /var/lib/iwos-agent/update-pending")

	if os.Getenv("IWOS_KEEP") != "" {
		t.Logf("panel is up at %s, data in %s", e.base, e.data)
		for !exists(filepath.Join(e.data, "stop")) {
			time.Sleep(time.Second)
		}
	}
	// --- a new droplet attaches itself; then the old one goes
	e.refused("POST", "/api/do/droplets", map[string]any{"name": "box-b", "region": "sgp1", "size": "s-1vcpu-1gb", "image": "ubuntu-24-04-x64", "keys": []int{5}}, "2FA")
	nb := e.ok("POST", "/api/do/droplets", map[string]any{"name": "box-b", "region": "sgp1", "size": "s-1vcpu-1gb", "image": "ubuntu-24-04-x64", "keys": []int{5}, "code": e.code()})["id"].(string)
	in(t, boxB, "cat > /root/user-data <<'X'\n"+do.userData+"X\nbash /root/user-data")
	eventually(t, "the new droplet", func() bool { return server(nb)["online"] == true })

	if p := e.ok("POST", "/api/confirm", map[string]string{"kind": "droplet.destroy", "target": sid}); p["token"] != "" {
		t.Fatal("a protected server can be destroyed")
	}
	e.confirm("server.unprotect", sid)
	log := e.mustJob(e.confirm("droplet.destroy", sid)["job"])
	// four apps and the mail, and the server's settings
	if strings.Count(log, `"step":"Upload","line":"","done":true`) != 5 || strings.Count(log, `"step":"Server settings","line":"","done":true`) != 1 {
		t.Errorf("not everything was backed up first:\n%s", log)
	}
	do.mu.Lock()
	if n := len(do.log); do.log[n-1] != "DELETE /v2/droplets/7" || do.log[n-2] != "POST /v2/droplets/7/actions" {
		t.Errorf("calls: %v", do.log)
	}
	do.mu.Unlock()
	pt = num(backups(blog)[0].(map[string]any)["id"])
	t.Log(e.mustJob(e.ok("POST", "/api/backups/"+pt+"/recover", map[string]string{"serverId": nb})))
	if out := get(boxB, "blog.example.test", "/"); !strings.Contains(out, "Before the backup") || !strings.HasSuffix(out, "[200]") {
		t.Fatalf("recovered site: %.500s", out)
	}
	if r := records(); !regexp.MustCompile(`"content":"` + regexp.QuoteMeta(ipB) + `","id":"[^"]*","name":"blog\.example\.test"`).MatchString(r) {
		t.Fatalf("the domain didn't follow: %s", r)
	}
	_, au := e.req("GET", "/api/audit", nil)
	for _, s := range []string{key, "s3-secret", "cf-good", "open sesame", "AVNS_"} {
		if strings.Contains(string(au), s) {
			t.Errorf("the audit log holds the secret %s", s)
		}
	}

}
