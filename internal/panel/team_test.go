package panel

import (
	"encoding/base32"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

// person is a second browser on the same panel.
func (c *client) person() *client {
	return &client{T: c.T, p: c.p, h: c.h, from: c.from, head: map[string]string{}}
}

func (c *client) invite(email, role, address string) string {
	c.Helper()
	c.reuseCodes()
	var r struct{ Token string }
	_ = json.Unmarshal([]byte(c.want(200, "POST", "/api/team/invites", map[string]string{"email": email, "role": role, "address": address, "code": c.code()})), &r)
	return r.Token
}

func (c *client) join(tok, name string) (secret []byte) {
	c.Helper()
	var v struct{ Secret string }
	_ = json.Unmarshal([]byte(c.want(200, "POST", "/api/join/begin", map[string]string{"token": tok})), &v)
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(v.Secret)
	if err != nil {
		c.Fatal(err)
	}
	c.want(200, "POST", "/api/join", map[string]string{"token": tok, "name": name, "password": pw, "code": totp(secret, time.Now().Unix()/30)})
	return secret
}

func TestRoles(t *testing.T) {
	src, err := os.ReadFile("http.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	c := newPanel(t, nil).setup()
	who := map[string]*client{}
	for _, role := range []string{"viewer", "developer", "admin"} {
		who[role] = c.person()
		who[role].join(c.invite(role+"@example.com", role, ""), role)
	}
	for l := range strings.Lines(string(src)) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l), `auth("`)
		if !ok {
			continue
		}
		pat, _, _ := strings.Cut(rest, `"`)
		used[pat] = true
		m, path, _ := strings.Cut(pat, " ")
		if path == "/api/live" || path == "/api/logout" {
			continue
		}
		path = strings.NewReplacer("{id}", "99", "{sid}", "s", "{doid}", "d", "{act}", "deploy").Replace(path)
		for role, p := range who {
			code, body := p.do(m, path, map[string]any{})
			refused := code == 403 && strings.Contains(body, "Your role is")
			if want := rank[role] < rank[roleFor(pat)]; refused != want {
				t.Errorf("%s as %s: refused %v, want %v (%d %s)", pat, role, refused, want, code, body)
			}
		}
		if m != "GET" && roleFor(pat) == "viewer" && path != "/api/elevate" {
			t.Errorf("a viewer may use %s", pat)
		}
	}
	for pat, role := range routeRole {
		if !used[pat] || rank[role] == 0 {
			t.Errorf("routeRole names %s, %s, which doesn't exist", pat, role)
		}
	}
	who["admin"].want(403, "POST", "/api/confirm", map[string]string{"kind": "team.remove", "target": "2"})
	c.p.db.Exec("UPDATE users SET role='chief' WHERE name='admin'")
	who["admin"].want(403, "GET", "/api/servers", nil)
}

func TestTeam(t *testing.T) {
	c := newPanel(t, func(cfg *Config) {
		cfg.Allow = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
		cfg.TrustProxy = []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")}
	}).setup()
	bad := func(code int, role, address string) {
		t.Helper()
		c.reuseCodes()
		c.want(code, "POST", "/api/team/invites", map[string]string{"email": "a@example.com", "role": role, "address": address, "code": c.code()})
	}
	bad(400, "owner", "")
	bad(400, "", "")
	for _, a := range []string{"0.0.0.0/0", "::/0", "10.0.0.0/16", "8.0.0.0/8", "x", "::ffff:0.0.0.0/96"} {
		bad(400, "viewer", a)
	}
	c.want(403, "POST", "/api/team/invites", map[string]string{"email": "a@example.com", "role": "viewer", "code": "000000"})

	// Somebody at another address is told which, and gets in once it's added.
	a := c.person()
	a.from = "198.51.100.7:99"
	if _, b := a.do("GET", "/api/state", nil); !strings.Contains(b, "198.51.100.7") {
		t.Fatal(b)
	}
	old := c.invite("a@example.com", "developer", "198.51.100.7")
	tok := c.invite("a@example.com", "developer", "198.51.100.7") // replaces the first
	a.want(403, "POST", "/api/join/begin", map[string]string{"token": old})
	a.want(400, "POST", "/api/join", map[string]string{"token": tok, "name": "Ann", "password": "short", "code": "1"})
	a.want(400, "POST", "/api/join", map[string]string{"token": tok, "name": "Ann", "password": pw, "code": "000000"})
	b := c.person()
	bTok := c.invite("b@example.com", "viewer", "")
	sec := a.join(tok, "Ann")
	a.want(403, "POST", "/api/join/begin", map[string]string{"token": tok})
	b.want(200, "POST", "/api/join/begin", map[string]string{"token": bTok})
	var v struct{ Secret string }
	_ = json.Unmarshal([]byte(b.want(200, "POST", "/api/join/begin", map[string]string{"token": bTok})), &v)
	bSec, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(v.Secret)
	b.want(409, "POST", "/api/join", map[string]string{"token": bTok, "name": "ann", "password": pw, "code": totp(bSec, time.Now().Unix()/30)})

	// Signing in works like the owner's.
	a.want(200, "POST", "/api/logout", nil)
	c.reuseCodes()
	a.want(200, "POST", "/api/login", map[string]string{"email": "a@example.com", "password": pw, "code": totp(sec, time.Now().Unix()/30)})

	// An invitation that is taken back or runs out takes its address along.
	c.invite("x@example.com", "viewer", "198.51.100.8")
	x := c.person()
	x.from = "198.51.100.8:1"
	x.want(200, "GET", "/api/state", nil)
	c.p.db.Exec("UPDATE invites SET expires_at=1 WHERE email='x@example.com'")
	if err := c.p.loadAllowed(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.want(403, "GET", "/api/state", nil)
	c.want(200, "DELETE", "/api/team/invites/2", nil)
	b.want(403, "POST", "/api/join/begin", map[string]string{"token": bTok})

	// A new role counts at once.
	c.reuseCodes()
	c.want(409, "PUT", "/api/team/1", map[string]any{"role": "viewer", "everything": true, "code": c.code()})
	c.want(400, "PUT", "/api/team/2", map[string]any{"role": "viewer", "code": c.code()})
	c.want(200, "PUT", "/api/team/2", map[string]any{"role": "viewer", "everything": true, "code": c.code()})
	a.want(403, "POST", "/api/apps/1/deploy", map[string]string{})

	// Addresses on their own.
	c.reuseCodes()
	c.want(200, "POST", "/api/team/addresses", map[string]string{"address": "203.0.113.9/24", "note": "Office", "code": c.code()})
	c.reuseCodes()
	c.want(409, "POST", "/api/team/addresses", map[string]string{"address": "203.0.113.0/24", "code": c.code()})
	c.from = "203.0.113.50:1"
	c.want(409, "DELETE", "/api/team/addresses", map[string]string{"prefix": "203.0.113.0/24"}) // the one in use
	c.from = "192.0.2.1:1000"
	c.want(200, "DELETE", "/api/team/addresses", map[string]string{"prefix": "203.0.113.0/24"})
	x.from = "203.0.113.50:1"
	x.want(403, "GET", "/api/state", nil)

	// Removing takes the login, the sessions and the address.
	if tok, _ := c.preview("team.remove", "1"); tok != "" {
		t.Fatal("the owner can be removed")
	}
	kill, pv := c.preview("team.remove", "2")
	if !strings.Contains(strings.Join(pv.Goes, " "), "198.51.100.7") {
		t.Fatalf("%+v", pv)
	}
	c.reuseCodes()
	c.want(200, "POST", "/api/confirm/run", map[string]any{"token": kill, "typed": "Ann", "code": c.code()})
	a.want(403, "GET", "/api/state", nil)
	a.from = c.from
	a.want(401, "GET", "/api/servers", nil)
	if l := c.want(200, "GET", "/api/team", nil); strings.Contains(l, "Ann") || strings.Contains(l, "198.51.100") {
		t.Fatal(l)
	}
	if l := c.want(200, "GET", "/api/audit", nil); !strings.Contains(l, "team.join") || strings.Contains(l, tok) {
		t.Fatal(l)
	}
}
