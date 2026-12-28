package panel

import (
	"encoding/base32"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResetLogin(t *testing.T) {
	c := newPanel(t, nil)
	dir := c.p.cfg.DataDir
	if _, err := NewLoginReset(dir); err == nil || !strings.Contains(err.Error(), "no owner yet") {
		t.Fatal(err)
	}
	c.setup()
	ann := c.person()
	ann.join(c.invite("ann@example.com", "admin", ""), "Ann")
	link := func() string {
		t.Helper()
		tok, err := NewLoginReset(dir)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	first, tok := link(), link()
	// Making a link changes nothing by itself.
	c.want(200, "GET", "/api/servers", nil)
	if st, err := os.Stat(filepath.Join(dir, resetFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatal(st, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, resetFile)); strings.Contains(string(b), tok) {
		t.Fatal("the file has the code")
	}

	n := c.person()
	n.want(403, "POST", "/api/reset/begin", map[string]string{"token": first}) // replaced
	n.want(403, "POST", "/api/reset/begin", map[string]string{"token": ""})
	n.want(403, "POST", "/api/reset", map[string]string{"token": "x", "password": pw, "code": "1"})
	var v struct{ Email, Secret string }
	_ = json.Unmarshal([]byte(n.want(200, "POST", "/api/reset/begin", map[string]string{"token": tok})), &v)
	sec, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(v.Secret)
	if err != nil || v.Email != "o@example.com" {
		t.Fatal(v, err)
	}
	const next = "another long password"
	code := func() string { return totp(sec, time.Now().Unix()/30) }
	n.want(400, "POST", "/api/reset", map[string]string{"token": tok, "password": "short", "code": code()})
	n.want(400, "POST", "/api/reset", map[string]string{"token": tok, "password": next, "code": "000000"})
	c.want(200, "GET", "/api/servers", nil)
	n.want(200, "POST", "/api/reset", map[string]string{"token": tok, "password": next, "code": code()})
	n.want(200, "GET", "/api/team", nil) // signed in, still the owner
	n.want(403, "POST", "/api/reset/begin", map[string]string{"token": tok})

	// The owner's old session and login are gone, the team stays signed in.
	c.want(401, "GET", "/api/servers", nil)
	ann.want(200, "GET", "/api/servers", nil)
	c.reuseCodes()
	c.want(403, "POST", "/api/login", map[string]string{"email": "o@example.com", "password": pw, "code": c.code()})
	c.reuseCodes()
	c.want(403, "POST", "/api/login", map[string]string{"email": "o@example.com", "password": pw, "code": code()})
	c.want(200, "POST", "/api/login", map[string]string{"email": "o@example.com", "password": next, "code": code()})
	if l := c.want(200, "GET", "/api/audit", nil); !strings.Contains(l, "login.reset") || strings.Contains(l, tok) {
		t.Fatal(l)
	}

	// It runs out.
	tok = link()
	b, _ := os.ReadFile(filepath.Join(dir, resetFile))
	var f loginReset
	_ = json.Unmarshal(b, &f)
	f.Expires = now()
	b, _ = json.Marshal(f)
	if err := os.WriteFile(filepath.Join(dir, resetFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	c.want(403, "POST", "/api/reset/begin", map[string]string{"token": tok})
}
