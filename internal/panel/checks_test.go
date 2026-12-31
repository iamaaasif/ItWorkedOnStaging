package panel

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func (c *client) lookNow() {
	c.Helper()
	if _, err := c.p.db.Exec("UPDATE checks SET next_at=0"); err != nil {
		c.Fatal(err)
	}
	if err := c.p.runChecks(c.Context()); err != nil {
		c.Fatal(err)
	}
}

func TestChecks(t *testing.T) {
	var code atomic.Int32
	code.Store(200)
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loop" {
			http.Redirect(w, r, "/loop", http.StatusFound)
			return
		}
		w.WriteHeader(int(code.Load()))
		_, _ = w.Write([]byte("Welcome to the shop"))
	}))
	defer site.Close()
	c := newPanel(t, func(cfg *Config) { cfg.PrivateIPs = true }).setup()
	c.p.stop() // the test looks by itself
	c.p.wg.Wait()
	c.p.ctx = context.Background()
	c.p.siteRoots = x509.NewCertPool()
	c.p.siteRoots.AddCert(site.Certificate())

	for _, bad := range []map[string]any{
		{"urls": []string{}, "every": 60}, {"urls": []string{site.URL}, "every": 1}, {"urls": []string{"ftp://example.com"}, "every": 60},
		{"urls": []string{"https://me:pw@example.com"}, "every": 60}, {"urls": []string{"file:///etc/passwd"}, "every": 60}, {"urls": []string{"https://a b"}, "every": 60},
		{"urls": []string{"https://ex_ample/"}, "every": 60}, {"urls": []string{"https://[fe80::1%25eth0]/"}, "every": 60},
	} {
		c.want(400, "POST", "/api/checks", bad)
	}
	c.want(200, "POST", "/api/checks", map[string]any{"urls": []string{site.URL}, "every": 60, "want": "the shop"})
	c.want(409, "POST", "/api/checks", map[string]any{"urls": []string{site.URL + "/"}, "every": 60})

	one := func() SiteCheck {
		t.Helper()
		k, err := c.p.check(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return *k
	}
	c.lookNow()
	if k := one(); k.Down || k.Error != "" || k.CertUntil != site.Certificate().NotAfter.Unix() || k.Day != (share{1, 0}) {
		t.Fatalf("%+v", k)
	}
	if b := c.want(200, "GET", "/api/overview", nil); strings.Contains(b, "is down") {
		t.Error(b)
	}

	// Once is no outage, twice is, and the end closes it.
	code.Store(503)
	c.lookNow()
	if k := one(); k.Down || k.Error != "It answers 503 Service Unavailable." || k.DownSince == 0 {
		t.Fatalf("%+v", k)
	}
	c.lookNow()
	c.lookNow()
	if k := one(); !k.Down || k.Day != (share{4, 3}) {
		t.Fatalf("%+v", k)
	}
	if b := c.want(200, "GET", "/api/overview", nil); !strings.Contains(b, "127.0.0.1 is down") || !strings.Contains(b, `"/uptime/1"`) {
		t.Error(b)
	}
	code.Store(401) // it asks for a password, so it is there
	if _, err := c.p.db.Exec("UPDATE checks SET want=''"); err != nil {
		t.Fatal(err)
	}
	c.lookNow()
	if b := c.want(200, "GET", "/api/checks/1", nil); one().Down || strings.Contains(b, `"until":0,"error"`) || strings.Count(b, `"since"`) != 1 {
		t.Error(b)
	}
	if _, err := c.p.db.Exec("UPDATE checks SET want='nowhere in it'"); err != nil {
		t.Fatal(err)
	}
	code.Store(200)
	c.lookNow()
	if k := one(); !strings.Contains(k.Error, `doesn't have the text "nowhere in it"`) {
		t.Errorf("%+v", k)
	}
	c.want(200, "PUT", "/api/checks/1", map[string]any{"every": 60, "paused": true})
	n := one().Day.N
	c.lookNow()
	if k := one(); k.Day.N != n || k.Error != "" {
		t.Errorf("looked while paused: %+v", k)
	}

	for address, want := range map[string]string{
		site.URL + "/loop": "redirects more than 5 times", "https://127.0.0.1:1/": "refused",
	} {
		if _, _, err := look(t.Context(), c.p.siteClient(), address, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", address, err)
		}
	}
	c.p.siteRoots = x509.NewCertPool()
	if _, _, err := look(t.Context(), c.p.siteClient(), site.URL, ""); err == nil || !strings.Contains(err.Error(), "certificate isn't valid") {
		t.Error(err)
	}
	c.confirm("check.remove", "1", "127.0.0.1")
	c.want(404, "GET", "/api/checks/1", nil)
}

// Outside of tests, no address leads a check to the panel's own network.
func TestChecksStayOutside(t *testing.T) {
	hit := false
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer inside.Close()
	p := &Panel{}
	port := inside.URL[strings.LastIndex(inside.URL, ":"):]
	for _, u := range []string{inside.URL, "http://localhost" + port, "http://[::ffff:127.0.0.1]" + port, "http://2130706433" + port, "http://0.0.0.0" + port, "http://169.254.169.254/metadata/v1/"} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		if _, _, err := look(ctx, p.siteClient(), u, ""); err == nil {
			t.Errorf("%s was opened", u)
		}
		cancel()
	}
	if hit {
		t.Error("something inside was reached")
	}
}

func TestUsage(t *testing.T) {
	c := newPanel(t, nil).setup()
	if _, err := c.p.db.Exec("INSERT INTO servers(id,name,created_at,hello) VALUES('srv_a','a',1,'{}')"); err != nil {
		t.Fatal(err)
	}
	for _, cpu := range []float64{10, 30, 80} {
		c.p.usage.add("srv_a", wire.Metrics{CPU: cpu, MemUsed: 100, MemTotal: 400, DiskUsed: 5, DiskTotal: 10, NetIn: 6})
		c.p.usage.add("srv_gone", wire.Metrics{CPU: cpu})
	}
	if err := c.p.writeUsage(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.p.usage.add("srv_a", wire.Metrics{CPU: 0, MemUsed: 100, MemTotal: 400})
	if err := c.p.writeUsage(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"day", "week", "month", "year"} {
		b := c.want(200, "GET", "/api/servers/srv_a/usage?range="+r, nil)
		if !strings.Contains(b, `"cpu":30,"cpuMax":80,"mem":100,"memTotal":400`) && r != "day" { // two rows if 5 minutes went by just now
			t.Errorf("%s: %s", r, b)
		}
	}
	c.want(400, "GET", "/api/servers/srv_a/usage?range=x", nil)
	if _, err := c.p.db.Exec("INSERT INTO usage SELECT server_id,step,at-4*86400,n,cpu,cpu_max,mem,mem_total,disk,disk_total,net_in,net_out FROM usage"); err != nil {
		t.Fatal(err)
	}
	if err := c.p.clean(t.Context()); err != nil {
		t.Fatal(err)
	}
	var fine, hourly int
	_ = c.p.db.QueryRow("SELECT count(*) FILTER (WHERE step=300 AND at<unixepoch()-3*86400),count(*) FILTER (WHERE step=3600 AND at<unixepoch()-3*86400) FROM usage").Scan(&fine, &hourly)
	if fine != 0 || hourly == 0 {
		t.Errorf("old rows: %d fine, %d hourly", fine, hourly)
	}
}

// confirm goes through both steps of a destructive action.
func (c *client) confirm(kind, target, typed string) {
	c.Helper()
	var v struct{ Token string }
	if err := json.Unmarshal([]byte(c.want(200, "POST", "/api/confirm", map[string]string{"kind": kind, "target": target})), &v); err != nil || v.Token == "" {
		c.Fatal("no token", err)
	}
	c.reuseCodes()
	c.want(400, "POST", "/api/confirm/run", map[string]any{"token": v.Token, "typed": typed + "x", "code": c.code()})
	c.want(403, "POST", "/api/confirm/run", map[string]any{"token": v.Token, "typed": typed})
	c.want(403, "POST", "/api/confirm/run", map[string]any{"token": v.Token, "typed": typed, "code": "000000"})
	c.want(200, "POST", "/api/confirm/run", map[string]any{"token": v.Token, "typed": typed, "code": c.code()})
}
