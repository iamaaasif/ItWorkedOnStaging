package panel

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

type client struct {
	*testing.T
	p      *Panel
	h      http.Handler
	cookie string
	from   string
	head   map[string]string
}

func newPanel(t *testing.T, change func(*Config)) *client {
	t.Helper()
	cfg := Config{DataDir: t.TempDir(), AgentHost: "127.0.0.1", AgentPort: "8443", DOBase: "http://127.0.0.1:1"}
	if change != nil {
		change(&cfg)
	}
	p, err := Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return &client{T: t, p: p, h: p.Handler(fstest.MapFS{"index.html": {Data: []byte("ui")}}), from: "192.0.2.1:1000", head: map[string]string{}}
}

func (c *client) do(method, path string, in any) (int, string) {
	c.Helper()
	b, _ := json.Marshal(in)
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r.RemoteAddr = c.from
	if c.cookie != "" {
		r.Header.Set("Cookie", c.cookie)
	}
	for k, v := range c.head {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	for _, k := range w.Result().Cookies() {
		if !k.Secure || !k.HttpOnly || k.SameSite != http.SameSiteStrictMode {
			c.Errorf("weak cookie: %v", k)
		}
		c.cookie = k.Name + "=" + k.Value
	}
	return w.Code, w.Body.String()
}

func (c *client) want(code int, method, path string, in any) string {
	c.Helper()
	got, body := c.do(method, path, in)
	if got != code {
		c.Fatalf("%s %s: got %d, want %d: %s", method, path, got, code, body)
	}
	return body
}

func (c *client) code() string { return totp(c.p.setupTOTP, time.Now().Unix()/30) }

func (c *client) reuseCodes() {
	if _, err := c.p.db.Exec("UPDATE users SET totp_step=0"); err != nil {
		c.Fatal(err)
	}
}

const pw = "correct horse battery"

func (c *client) setup() *client {
	c.Helper()
	c.want(200, "POST", "/api/setup", map[string]string{"token": c.p.setupToken, "email": "O@example.com", "name": "O", "password": pw, "code": c.code()})
	return c
}

func TestTOTP(t *testing.T) { // RFC 6238, appendix B, last six digits
	key := []byte("12345678901234567890")
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 20000000000: "353130"} {
		if got := totp(key, at/30); got != want {
			t.Errorf("at %d: got %s, want %s", at, got, want)
		}
	}
	at := time.Unix(1111111109, 0)
	if totpStep(key, "081804", at.Add(30*time.Second)) == 0 || totpStep(key, "081804", at.Add(90*time.Second)) != 0 {
		t.Error("drift window is wrong")
	}
}

func TestSignIn(t *testing.T) {
	c := newPanel(t, nil)
	c.want(403, "POST", "/api/setup", map[string]string{"token": ""})
	c.setup()
	c.want(409, "POST", "/api/setup", map[string]string{"token": c.p.setupToken})
	c.want(200, "GET", "/api/servers", nil)
	c.want(200, "POST", "/api/logout", nil)
	c.want(401, "GET", "/api/servers", nil)

	in := map[string]string{"email": "o@example.com", "password": pw, "code": c.code()}
	c.want(403, "POST", "/api/login", in) // the code was used by setup
	c.reuseCodes()
	c.want(200, "POST", "/api/login", in)
	c.want(200, "GET", "/api/servers", nil)
	c.want(403, "POST", "/api/login", in) // and now by this login

	for range 5 {
		c.do("POST", "/api/login", map[string]string{"email": "o@example.com", "password": "wrong", "code": "000000"})
	}
	c.reuseCodes()
	c.want(429, "POST", "/api/login", in)
	c.from = "192.0.2.9:1" // another address doesn't help guessing the same account
	c.want(429, "POST", "/api/login", in)
}

// Codes tried at the same moment must not all get in before the first counts.
func TestGuessingAtOnce(t *testing.T) {
	c := newPanel(t, nil).setup()
	var looked atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			if c.p.tries.take("2fa:1") <= 0 {
				looked.Add(1)
			}
		})
	}
	wg.Wait()
	if n := looked.Load(); n > 5 {
		t.Fatalf("%d tries were looked at", n)
	}
	c.want(429, "POST", "/api/elevate", map[string]string{"code": "000000"})
	c.p.tries.ok("2fa:1")
	for range 20 { // good codes never add up
		c.reuseCodes()
		c.want(200, "POST", "/api/elevate", map[string]string{"code": c.code()})
	}
}

func TestSessionsExpire(t *testing.T) {
	c := newPanel(t, nil).setup()
	set := func(q string, v int64) {
		if _, err := c.p.db.Exec(q, v); err != nil {
			t.Fatal(err)
		}
	}
	set("UPDATE sessions SET seen_at=?", now()-int64(sessionIdle.Seconds())-5)
	c.want(401, "GET", "/api/servers", nil)
}

// Every API route except the ones needed to get in must refuse strangers.
func TestEverythingNeedsSignIn(t *testing.T) {
	c := newPanel(t, nil)
	src, err := os.ReadFile("http.go")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for l := range strings.Lines(string(src)) {
		l = strings.TrimSpace(l)
		rest, ok := strings.CutPrefix(l, `auth("`)
		if !ok {
			continue
		}
		pat, _, _ := strings.Cut(rest, `"`)
		m, path, _ := strings.Cut(pat, " ")
		c.want(401, m, strings.NewReplacer("{id}", "1", "{sid}", "s", "{doid}", "d", "{act}", "deploy").Replace(path), map[string]any{})
		n++
	}
	if n < 40 {
		t.Fatalf("only %d routes checked", n)
	}
	open := strings.Count(string(src), `open("`)
	if open != 10 {
		t.Fatalf("%d routes are open without signing in, expected 8; is the new one meant to be?", open)
	}
}

func TestForeignRequests(t *testing.T) {
	c := newPanel(t, nil).setup()
	c.head = map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	c.want(403, "POST", "/api/products", map[string]string{"name": "X"})

	c = newPanel(t, func(cfg *Config) {
		cfg.Allow = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
		cfg.TrustProxy = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	})
	c.want(403, "GET", "/", nil)
	c.head["CF-Connecting-IP"] = "198.51.100.7"
	c.want(403, "GET", "/", nil) // the header counts only from a trusted proxy
	c.from = "127.0.0.1:5"
	c.want(200, "GET", "/", nil)
}

func (c *client) preview(kind, target string) (tok string, pv Preview) {
	c.Helper()
	var out struct {
		Token   string
		Preview Preview
	}
	_ = json.Unmarshal([]byte(c.want(200, "POST", "/api/confirm", map[string]string{"kind": kind, "target": target})), &out)
	return out.Token, out.Preview
}

func TestConfirmation(t *testing.T) {
	c := newPanel(t, nil).setup()
	c.want(200, "POST", "/api/products", map[string]string{"name": "Shop"})
	tok, pv := c.preview("product.delete", "1")
	run := func(typed, code string) map[string]string {
		return map[string]string{"token": tok, "typed": typed, "code": code}
	}
	c.want(400, "POST", "/api/confirm/run", run("shop", c.code()))
	c.want(403, "POST", "/api/confirm/run", run(pv.Type, ""))
	c.want(409, "POST", "/api/confirm/run", map[string]string{"token": "made-up", "typed": pv.Type})

	// If what would go has changed since the preview, nothing goes.
	c.want(200, "PUT", "/api/env", map[string]any{"product": 1, "env": "staging", "set": []map[string]any{{"key": "A", "value": "1"}}})
	c.reuseCodes()
	c.want(409, "POST", "/api/confirm/run", run(pv.Type, c.code()))
	c.want(200, "GET", "/api/products/1", nil)

	// A viewer can't, even with everything right.
	c.p.db.Exec("UPDATE users SET role='developer'")
	c.want(403, "POST", "/api/confirm", map[string]string{"kind": "product.delete", "target": "1"})
	c.p.db.Exec("UPDATE users SET role='owner'")

	tok, pv = c.preview("product.delete", "1")
	c.reuseCodes()
	c.want(200, "POST", "/api/confirm/run", run(pv.Type, c.code()))
	c.want(409, "POST", "/api/confirm/run", run(pv.Type, c.code()))
	c.want(404, "GET", "/api/products/1", nil)

	// Servers start out protected.
	c.want(200, "POST", "/api/servers", map[string]string{"name": "web"})
	var id string
	c.p.db.QueryRow("SELECT id FROM servers").Scan(&id)
	if tok, pv := c.preview("server.remove", id); tok != "" || pv.Block == "" {
		t.Fatal("a protected server can be detached")
	}
}

func TestSecretsAtRest(t *testing.T) {
	c := newPanel(t, nil).setup()
	c.want(200, "POST", "/api/products", map[string]string{"name": "Shop"})
	c.want(200, "PUT", "/api/env", map[string]any{"product": 1, "env": "production", "set": []map[string]any{{"key": "K", "value": "very-secret-value", "secret": true}, {"key": "P", "value": "plain"}}})
	if b := c.want(200, "GET", "/api/env?product=1&env=production", nil); strings.Contains(b, "very-secret") || !strings.Contains(b, "plain") {
		t.Fatal(b)
	}
	c.want(403, "GET", "/api/env/reveal?product=1&env=production", nil)
	c.reuseCodes()
	c.want(200, "POST", "/api/elevate", map[string]string{"code": c.code()})
	if b := c.want(200, "GET", "/api/env/reveal?product=1&env=production", nil); !strings.Contains(b, "very-secret-value") {
		t.Fatal(b)
	}
	c.p.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	raw, err := os.ReadFile(c.p.cfg.DataDir + "/panel.db")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"very-secret-value", "plain\x00", pw, string(c.p.setupTOTP)} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("the database file holds %q in the clear", s)
		}
	}
	// A value moved to another row can't be opened there.
	c.p.db.Exec("UPDATE env_vars SET value=(SELECT value FROM env_vars WHERE key='K') WHERE key='P'")
	c.want(500, "GET", "/api/env?product=1&env=production", nil)
}

func TestAuditIsAppendOnly(t *testing.T) {
	c := newPanel(t, nil).setup()
	for _, q := range []string{"DELETE FROM audit", "UPDATE audit SET who='x'"} {
		if _, err := c.p.db.Exec(q); err == nil {
			t.Errorf("%s worked", q)
		}
	}
}

func TestDOClientNeverDeletes(t *testing.T) {
	hit := false
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer s.Close()
	for _, m := range []string{"DELETE", "PUT", "PATCH"} {
		for _, path := range []string{"/v2/apps/1", "/v2/databases/9cc10173-e9ea-4176-9dbc-a4cee4c4ff30", "/v2/databases/9cc10173-e9ea-4176-9dbc-a4cee4c4ff30/dbs/a",
			"/v2/droplets", "/v2/droplets?tag_name=iwos", "/v2/droplets/7/../../apps/1", "/v2/droplets/7/destroy_with_associated_resources/dangerous", "/v2/snapshots/1"} {
			if err := (doClient{s.URL, "t"}).do(t.Context(), m, path, nil, nil); err == nil || hit {
				t.Errorf("%s %s was sent", m, path)
			}
		}
	}
}
