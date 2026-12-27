package panel

import (
	"encoding/json"
	"strings"
	"testing"
)

func (c *client) setVars(env string, set ...map[string]any) {
	c.Helper()
	c.want(200, "PUT", "/api/env", map[string]any{"product": 1, "env": env, "set": set})
}

func (c *client) shown(env string) string {
	c.Helper()
	c.reuseCodes()
	c.want(200, "POST", "/api/elevate", map[string]string{"code": c.code()})
	return c.want(200, "GET", "/api/env?product=1&env="+env, nil) + c.want(200, "GET", "/api/env/reveal?product=1&env="+env, nil)
}

func (c *client) export(env, pass string) map[string]any {
	c.Helper()
	c.reuseCodes()
	var f map[string]any
	if err := json.Unmarshal([]byte(c.want(200, "POST", "/api/env/export", map[string]any{"product": 1, "env": env, "pass": pass, "code": c.code()})), &f); err != nil {
		c.Fatal(err)
	}
	return f
}

func (c *client) openFile(env, pass string, f map[string]any) string {
	c.Helper()
	var r struct{ Target string }
	b := c.want(200, "POST", "/api/env/open", map[string]any{"product": 1, "env": env, "pass": pass, "file": f})
	if err := json.Unmarshal([]byte(b), &r); err != nil || strings.Contains(b, "s3cret") {
		c.Fatal(err, b)
	}
	return r.Target
}

func TestEnvBackupFile(t *testing.T) {
	const pass = "correct horse battery"
	c := newPanel(t, nil).setup()
	c.want(200, "POST", "/api/products", map[string]string{"name": "Shop"})
	c.want(400, "POST", "/api/env/export", map[string]any{"product": 1, "env": "production", "pass": pass, "code": c.code()}) // nothing there
	c.setVars("production", map[string]any{"key": "K", "value": "s3cret-value", "secret": true}, map[string]any{"key": "P", "value": "line 1\nit's \"2\" $X"})

	// It takes a good passphrase and a fresh code, and hides everything.
	c.want(400, "POST", "/api/env/export", map[string]any{"product": 1, "env": "production", "pass": "short", "code": c.code()})
	if code, _ := c.do("POST", "/api/env/export", map[string]any{"product": 1, "env": "production", "pass": pass, "code": "000000"}); code < 400 {
		t.Fatal("exported without a code")
	}
	f := c.export("production", pass)
	if b, _ := json.Marshal(f); strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "line 1") {
		t.Fatalf("%s", b)
	}

	// The same values have nothing to restore.
	if tok, pv := c.preview("env.restore", c.openFile("production", pass, f)); tok != "" || !strings.Contains(pv.Block, "nothing to restore") {
		t.Fatalf("%+v", pv)
	}

	// Damage, a wrong passphrase and a changed label are all refused.
	c.want(400, "POST", "/api/env/open", map[string]any{"product": 1, "env": "production", "pass": pass + "x", "file": f})
	other := map[string]any{}
	for k, v := range f {
		other[k] = v
	}
	other["environment"] = "staging"
	c.want(400, "POST", "/api/env/open", map[string]any{"product": 1, "env": "production", "pass": pass, "file": other})
	c.want(400, "POST", "/api/env/open", map[string]any{"product": 1, "env": "production", "pass": pass, "file": map[string]any{"kind": "x"}})

	c.want(200, "PUT", "/api/env", map[string]any{"product": 1, "env": "production", "unset": []string{"P"}, "set": []map[string]any{{"key": "K", "value": "new", "secret": true}, {"key": "N", "value": "1"}}})
	target := c.openFile("production", pass, f)
	tok, pv := c.preview("env.restore", target)
	all := strings.Join(append(pv.Goes, pv.Notes...), "\n")
	if tok == "" || !pv.TwoFA || strings.Contains(all, "s3cret") || strings.Contains(all, "This file is from") {
		t.Fatalf("%+v", pv)
	}
	for _, s := range []string{"values of K,", "there then: N", "come back: P."} {
		if !strings.Contains(all, s) {
			t.Errorf("no %q in %s", s, all)
		}
	}
	run := func(tok, typed, code string) map[string]any {
		return map[string]any{"token": tok, "typed": typed, "code": code}
	}
	c.reuseCodes()
	c.want(400, "POST", "/api/confirm/run", run(tok, "nope", c.code()))
	c.want(200, "POST", "/api/confirm/run", run(tok, pv.Type, c.code()))
	got := c.shown("production")
	if !strings.Contains(got, "s3cret-value") || !strings.Contains(got, `line 1\nit's \"2\" $X`) || strings.Contains(got, `"N"`) {
		t.Fatal(got)
	}
	if code, _ := c.do("POST", "/api/confirm", map[string]string{"kind": "env.restore", "target": target}); code != 409 {
		t.Fatal("a restored file stays open")
	}
	if h := c.want(200, "GET", "/api/env/history?product=1&env=production", nil); strings.Count(h, `"id"`) != 3 {
		t.Fatal("the restore can't be undone: " + h)
	}

	// In another place, and another panel, it says where it comes from.
	d := newPanel(t, nil).setup()
	d.want(200, "POST", "/api/products", map[string]string{"name": "Other"})
	tok, pv = d.preview("env.restore", d.openFile("staging", pass, f))
	if !strings.Contains(strings.Join(pv.Notes, "\n"), "This file is from Shop") {
		t.Fatalf("%+v", pv)
	}
	d.reuseCodes()
	d.want(200, "POST", "/api/confirm/run", run(tok, pv.Type, d.code()))
	if got := d.shown("staging"); !strings.Contains(got, "s3cret-value") {
		t.Fatal(got)
	}
	var log string
	c.p.db.QueryRow("SELECT group_concat(action||detail) FROM audit").Scan(&log)
	if !strings.Contains(log, "env.export") || !strings.Contains(log, "env.restore") || strings.Contains(log, "s3cret") {
		t.Fatal(log)
	}
}

func TestEnvInBackups(t *testing.T) {
	c := newPanel(t, nil).setup()
	c.want(200, "POST", "/api/products", map[string]string{"name": "Shop"})
	c.want(200, "POST", "/api/servers", map[string]string{"name": "web"})
	for _, q := range []string{
		`INSERT INTO apps(name,product_id,server_id,environment,port,spec,created_at) SELECT 'shop',1,id,'production',4100,'{"name":"shop","kind":"node"}',1 FROM servers`,
		"INSERT INTO stores(id,name,kind,url,key_id,secret,password,created_at) VALUES(1,'s','other','u','k',x'00',x'00',1)",
	} {
		if _, err := c.p.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.p.db.Exec("INSERT INTO databases(app_id,engine,name,user,password,created_at) VALUES(1,'mysql','shop','shop',?,1)", c.p.vault.seal("pw", "database::shop")); err != nil {
		t.Fatal(err)
	}
	set := func(k, v string) {
		c.want(200, "PUT", "/api/env", map[string]any{"app": 1, "set": []map[string]any{{"key": k, "value": v, "secret": false}}})
	}
	set("A", "then")
	set("DB_PASSWORD", "old-login")
	a, err := c.p.app(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	box, err := c.p.sealPointEnv(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	for i, env := range []any{box, nil} {
		if _, err := c.p.db.Exec(`INSERT INTO snapshots(id,store_id,snapshot,kind,app_id,server_id,folder,name,detail,why,at,bytes,added,env) VALUES(?,1,'x','app',1,'','f','shop','{}','',1,0,0,?)`, i+1, env); err != nil {
			t.Fatal(err)
		}
	}
	set("A", "now")
	set("DB_PASSWORD", "new-login")
	if code, b := c.do("POST", "/api/confirm", map[string]string{"kind": "env.restore", "target": "backup:2"}); code != 409 || !strings.Contains(b, "no env vars") {
		t.Fatal(code, b)
	}
	tok, pv := c.preview("env.restore", "backup:1")
	if len(pv.Goes) != 1 || strings.Contains(pv.Goes[0], "DB_PASSWORD") {
		t.Fatalf("%+v", pv)
	}
	c.reuseCodes()
	c.want(200, "POST", "/api/confirm/run", map[string]any{"token": tok, "typed": "shop", "code": c.code()})
	if b := c.want(200, "GET", "/api/env?app=1", nil); !strings.Contains(b, `"then"`) || !strings.Contains(b, "new-login") {
		t.Fatal(b)
	}
}
