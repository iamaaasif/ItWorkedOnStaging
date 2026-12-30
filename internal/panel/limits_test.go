package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// limitedWorld has two of everything. Number 1 is Mine, on srv_mine. Number 2
// is somebody else's, and everything about it has zz in its name.
func limitedWorld(t *testing.T) *client {
	c := newPanel(t, nil).setup()
	seal := c.p.vault.seal
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO servers(id,name,created_at,hello) VALUES('srv_mine','mine',1,'{}'),('srv_zz','zzbox',1,'{}')`, nil},
		{`INSERT INTO products(id,name,created_at) VALUES(1,'Mine',1),(2,'zzproduct',1)`, nil},
		{`INSERT INTO apps(id,name,product_id,server_id,environment,port,spec,created_at,live) VALUES
			(1,'mineapp',1,'srv_mine','production',4100,'{"name":"mineapp","kind":"node"}',1,'x'),(2,'zzapp',2,'srv_zz','production',4100,'{"name":"zzapp","kind":"node"}',1,'x')`, nil},
		{`INSERT INTO docker_apps(id,server_id,project,product_id,environment,spec,created_at) VALUES(1,'srv_mine','minedock',1,'staging','{"project":"minedock"}',1),(2,'srv_zz','zzdock',2,'staging','{"project":"zzdock"}',1)`, nil},
		{`INSERT INTO domains(id,host,server_id,kind,app_id,dns,created_at,status,error) VALUES(1,'mine.example.com','srv_mine','app',1,'manual',1,'failed','x'),(2,'zz.example.com','srv_zz','app',2,'manual',1,'failed','x'),(3,'zzport.example.com','srv_zz','port',0,'manual',1,'active','')`, nil},
		{`INSERT INTO databases(id,app_id,engine,name,user,password,created_at) VALUES(1,1,'mysql','minedb','u',?,1),(2,2,'mysql','zzdb','u',?,1)`, []any{seal("pw", "database::minedb"), seal("pw", "database::zzdb")}},
		{`INSERT INTO stores(id,name,kind,url,key_id,secret,password,created_at) VALUES(1,'s','other','u','k',?,?,1)`, []any{seal("s", "store:u:secret"), seal("s", "store:u:password")}},
		{`INSERT INTO own_dbs(id,server_id,place,name,engine,created_at) VALUES(1,'srv_mine','docker/minedock/c1','mineown','mongo',1),(2,'srv_zz','docker/zzdock/c1','zzown','mongo',1),(3,'srv_zz','host/pg','zzhost','postgres',1)`, nil},
		{`INSERT INTO plans(kind,app_id,server_id,store_id,every,at_hour,keep,next_at,last_error) VALUES('app',1,'',1,'daily',1,'{}',1,'x'),('app',2,'',1,'daily',1,'{}',1,'zz'),('docker',2,'',1,'daily',1,'{}',1,'zz'),
			('db',2,'',1,'daily',1,'{}',1,'zz'),('mail',0,'srv_zz',1,'daily',1,'{}',1,'zz'),('server',0,'srv_zz',1,'daily',1,'{}',1,'zz'),('panel',0,'',1,'daily',1,'{}',1,'zz')`, nil},
		{`INSERT INTO snapshots(id,store_id,snapshot,kind,app_id,server_id,folder,name,detail,why,at,bytes,added) VALUES(1,1,'x','app',1,'srv_mine','f','mineapp','{}','',1,0,0),(2,1,'x','app',2,'srv_zz','f','zzapp','{}','',1,0,0),
			(3,1,'x','docker',2,'srv_zz','f','zzdock','{}','',1,0,0),(4,1,'x','db',2,'srv_zz','f','zzown','{"own":{"engine":"mongo"}}','',1,0,0),(5,1,'x','mail',0,'srv_zz','f','zzmail','{}','',1,0,0),(6,1,'x','panel',0,'','f','zzpanel','{}','',1,0,0)`, nil},
		{`INSERT INTO jobs(id,kind,title,app_id,server_id,status,by,started_at) VALUES(1,'deploy','Deploy mineapp',1,'srv_mine','ok','O',1),(2,'deploy','Deploy zzapp',2,'srv_zz','ok','O',1),(3,'x','zz of the panel',0,'','ok','O',1)`, nil},
		{`INSERT INTO checks(id,url,host,every,created_at,next_at,fails,down_since,error) VALUES(1,'https://mine.example.com/','mine.example.com',300,1,9999999999,2,1,'x'),(2,'https://zz.example.com/','zz.example.com',300,1,9999999999,2,1,'zz'),(3,'https://other-zz.example.com/','other-zz.example.com',300,1,9999999999,0,0,'')`, nil},
		{`INSERT INTO mail_servers(server_id,host,status,error) VALUES('srv_mine','mail.mine.com','active',''),('srv_zz','mail.zz.com','failed','zz')`, nil},
		{`INSERT INTO mail_domains(domain,server_id,created_at) VALUES('mine.com','srv_mine',1),('zz.com','srv_zz',1)`, nil},
		{`INSERT INTO mailboxes(address,server_id,hash,quota_mb,created_at) VALUES('a@zz.com','srv_zz','x',1,1)`, nil},
		{`INSERT INTO product_links(product_id,environment,kind,ref,name) VALUES(1,'production','platform','doid-mine','m'),(2,'production','platform','doid-zz','zz'),(2,'production','cluster','clu-zz','zz')`, nil},
		{`INSERT INTO env_vars(product_id,app_id,environment,key,value,secret,updated_by,updated_at) VALUES(2,0,'production','ZZ',?,0,'O',1)`, []any{seal("zz", "env:2:0:production:ZZ")}},
		{`INSERT INTO env_history(id,product_id,app_id,environment,at,by,changes,snapshot) VALUES(2,2,2,'production',1,'O','zz',x'00')`, nil},
	} {
		if _, err := c.p.db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%.60s: %v", q.sql, err)
		}
	}
	c.p.do.data.Apps = []DOApp{{ID: "doid-mine"}, {ID: "doid-zz"}}
	c.p.do.data.Databases = []DODatabase{{ID: "clu-zz", Name: "zzcluster"}}
	c.p.do.data.Droplets = []Droplet{{Name: "zzdroplet"}}
	c.p.do.data.Error = "zz"
	return c
}

func (c *client) limited(name, role string, l Limits) *client {
	c.Helper()
	c.reuseCodes()
	var r struct{ Token string }
	_ = json.Unmarshal([]byte(c.want(200, "POST", "/api/team/invites", map[string]any{"email": name + "@example.com", "role": role, "code": c.code(), "limits": l})), &r)
	p := c.person()
	p.join(r.Token, name)
	return p
}

func patterns(t *testing.T) (l []string) {
	src, err := os.ReadFile("http.go")
	if err != nil {
		t.Fatal(err)
	}
	for s := range strings.Lines(string(src)) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(s), `auth("`); ok {
			pat, _, _ := strings.Cut(rest, `"`)
			l = append(l, pat)
		}
	}
	return
}

func TestLimits(t *testing.T) {
	c := limitedWorld(t)
	who := map[string]*client{
		"server":  c.limited("ann", "admin", Limits{Servers: []string{"srv_mine"}}),
		"product": c.limited("bob", "admin", Limits{Products: []int64{1}}),
	}
	if _, err := c.p.plans(withLimit(t.Context(), 2), "1=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.p.points(withLimit(t.Context(), 2), "1=1"); err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	foreign := map[string]any{ // every way in which a body names something
		"kind": "app", "appId": 2, "app": 2, "serverId": "srv_zz", "server": "srv_zz", "productId": 2, "product": 2, "env": "production", "environment": "production",
		"project": "zzdock", "ref": "2", "tags": []string{"x"}, "id": 2, "storeId": 1, "every": "daily", "keep": map[string]int{"last": 1}, "host": "new.example.com", "dns": "manual",
		"domain": "zz.com", "address": "b@zz.com", "from": "b@zz.com", "to": []string{"a@b.co"}, "quotaMB": 100, "password": pw, "name": "newname", "pass": "a long passphrase",
		"set": []any{}, "spec": map[string]any{"name": "newname", "kind": "static"}, "code": "000000", "backup": 2, "container": "c1",
	}
	for _, pat := range patterns(t) {
		routes[pat] = true
		m, path, _ := strings.Cut(pat, " ")
		if path == "/api/live" || path == "/api/logout" || path == "/api/elevate" || path == "/api/confirm" || path == "/api/confirm/run" {
			continue
		}
		numbered := strings.Contains(path, "{")
		path = strings.NewReplacer("{id}", "2", "{sid}", "srv_zz", "{project}", "zzdock", "{doid}", "doid-zz", "{act}", "deploy").Replace(path)
		if path == "/api/env" || strings.HasPrefix(path, "/api/env/") {
			path += "?app=2&env=production"
		}
		if path == "/api/mail/check" {
			path += "?domain=zz.com"
		}
		for name, p := range who {
			code, body := p.do(m, path, foreign)
			list := !numbered && m == "GET" && !strings.Contains(path, "?")
			switch {
			case list && code == 200:
				if strings.Contains(body, "zz") {
					t.Errorf("%s shows %s %s", pat, name, body)
				}
			case code == 200 || code >= 500 || code == 409 && !strings.Contains(body, "Mail isn't set up"):
				t.Errorf("%s as %s: %d %s", pat, name, code, body)
			case numbered && code != 404 && code != 403:
				t.Errorf("%s as %s looked at the request first: %d %s", pat, name, code, body)
			}
		}
	}
	for pat := range limitedRoute {
		if !routes[pat] || strings.Contains(pat, "{sid}") {
			t.Errorf("limitedRoute names %s", pat)
		}
	}
	for pat := range productDocker {
		if !routes[pat] {
			t.Errorf("productDocker names %s", pat)
		}
	}

	// Confirmed actions, on each kind of target.
	for kind := range destroyers {
		for _, target := range []string{"2", "3", "4", "5", "2:all", "4:all", "2:x", "3:DELETE FROM t", `2:{"table":"t","do":"drop"}`, "srv_zz", "srv_zz:zzdock", "srv_zz:zzdock:c", "srv_zz:zz.com", "srv_zz?runner=pm2&name=x&home=/root&user=root",
			"a@zz.com", "zz.com", "5:a@zz.com", "backup:2", "s:1"} {
			for name, p := range who {
				code, body := p.do("POST", "/api/confirm", map[string]string{"kind": kind, "target": target})
				if code == 200 || code >= 500 || strings.Contains(body, "zz") && !strings.Contains(body, "to a mail server first") {
					t.Errorf("%s %s as %s: %d %s", kind, target, name, code, body)
				}
			}
		}
	}

	// What is theirs is there.
	for name, paths := range map[string][]string{
		"server":  {"/api/servers/srv_mine", "/api/apps/1", "/api/products/1", "/api/jobs/1/stream", "/api/env?app=1", "/api/mail"},
		"product": {"/api/apps/1", "/api/products/1", "/api/jobs/1/stream", "/api/env?app=1", "/api/env?product=1&env=production"},
	} {
		for _, path := range paths {
			if b := who[name].want(200, "GET", path, nil); !strings.Contains(strings.ToLower(b), "mine") && !strings.Contains(path, "env") {
				t.Errorf("%s as %s: %s", path, name, b)
			}
		}
		for path, want := range map[string]string{"/api/domains": "mine.example.com", "/api/checks": "mine.example.com", "/api/backups": "mineapp", "/api/databases": "minedb", "/api/jobs": "Deploy mineapp", "/api/docker": "minedock", "/api/apps": "mineapp", "/api/overview": "mine.example.com"} {
			if b := who[name].want(200, "GET", path, nil); !strings.Contains(b, want) {
				t.Errorf("%s as %s: %s", path, name, b)
			}
		}
	}
	who["product"].want(404, "GET", "/api/servers/srv_mine", nil)
	who["product"].want(409, "GET", "/api/servers/srv_mine/docker/minedock", nil) // allowed, and the server is offline
	who["product"].want(404, "GET", "/api/servers/srv_mine/docker/minedock/file", nil)
	who["product"].want(404, "GET", "/api/servers/srv_mine/docker/-/db", nil)
	who["server"].want(404, "GET", "/api/env?product=1&env=production", nil)
	who["server"].want(404, "GET", "/api/do/apps/doid-mine", nil)
	if b := who["product"].want(200, "GET", "/api/do", nil); !strings.Contains(b, "doid-mine") {
		t.Error(b)
	}

	for _, u := range who {
		u.want(403, "POST", "/api/checks", map[string]any{"urls": []string{"https://zz.example.com/other"}, "every": 300})
		u.want(200, "GET", "/api/checks/1", nil)
		u.want(404, "PUT", "/api/checks/2", map[string]any{"every": 300})
	}

	// Live events.
	for _, x := range []struct {
		topic, data string
		hears       bool
	}{{"server", `{"id":"srv_zz","online":true}`, false}, {"metrics", `{"id":"srv_mine"}`, true}, {"job", `{"id":2}`, false}, {"job", `{"id":1}`, true},
		{"audit", `{"who":"O"}`, false}, {"audit", `{"who":"ann"}`, true}, {"else", `{}`, false}} {
		if got := c.p.mayHear(withLimit(t.Context(), 2), "ann", event{x.topic, []byte(x.data)}); got != x.hears {
			t.Errorf("%s %s: %v", x.topic, x.data, got)
		}
	}

	// A limit changes at once, and goes along with what it names.
	c.reuseCodes()
	c.want(400, "PUT", "/api/team/2", map[string]any{"role": "admin", "limits": Limits{}, "code": c.code()})
	c.want(400, "PUT", "/api/team/2", map[string]any{"role": "admin", "limits": Limits{Servers: []string{"nope"}}, "code": c.code()})
	c.want(200, "PUT", "/api/team/2", map[string]any{"role": "viewer", "limits": Limits{Servers: []string{"srv_zz"}}, "code": c.code()})
	who["server"].want(200, "GET", "/api/apps/2", nil)
	who["server"].want(404, "GET", "/api/apps/1", nil)
	if b := c.want(200, "GET", "/api/team", nil); !strings.Contains(b, `"limits":{"servers":["srv_zz"],"products":[]}`) || !strings.Contains(b, `"limits":null`) {
		t.Error(b)
	}
	for _, tb := range []string{"apps", "docker_apps", "domains", "mail_domains", "mail_servers"} {
		if _, err := c.p.db.Exec(fmt.Sprintf("DELETE FROM %s WHERE server_id='srv_zz'", tb)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.p.db.Exec("DELETE FROM servers WHERE id='srv_zz'"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/servers", "/api/apps", "/api/domains", "/api/docker"} {
		if b := who["server"].want(200, "GET", path, nil); strings.Contains(b, "mine") {
			t.Errorf("%s: %s", path, b)
		}
	}
	c.reuseCodes()
	c.want(200, "PUT", "/api/team/2", map[string]any{"role": "viewer", "everything": true, "code": c.code()})
	who["server"].want(200, "GET", "/api/servers/srv_mine", nil)
}
