package panel

import (
	"context"
	"testing"
	"time"
)

func TestNextRun(t *testing.T) {
	at := time.Date(2026, 12, 22, 13, 30, 0, 0, time.UTC) // a Tuesday
	for _, c := range []struct {
		every string
		hour  int
		want  string
	}{
		{"hourly", 0, "2026-12-22 14"}, {"6h", 1, "2026-12-22 19"}, {"6h", 2, "2026-12-22 14"},
		{"daily", 14, "2026-12-22 14"}, {"daily", 13, "2026-12-23 13"},
		{"weekly", 2*24 + 14, "2026-12-22 14"}, {"weekly", 2*24 + 13, "2026-12-29 13"}, {"weekly", 0, "2026-12-27 00"},
	} {
		if got := nextRun(c.every, c.hour, at).Format("2006-01-02 15"); got != c.want {
			t.Errorf("%s %d: %s, want %s", c.every, c.hour, got, c.want)
		}
	}
}

func TestMergeSPF(t *testing.T) {
	for _, c := range [][3]string{
		{"v=spf1 include:_spf.google.com ~all", "mx ip4:192.0.2.1", "v=spf1 include:_spf.google.com mx ip4:192.0.2.1 ~all"},
		{"v=spf1 mx -all", "mx ip4:192.0.2.1", "v=spf1 mx ip4:192.0.2.1 -all"},
		{"v=spf1 mx ip4:192.0.2.1 -all", "mx ip4:192.0.2.1", "v=spf1 mx ip4:192.0.2.1 -all"},
		{"v=spf1", "mx", "v=spf1 mx"},
		{"v=spf1 redirect=_spf.example.com", "mx", "v=spf1 mx redirect=_spf.example.com"},
	} {
		if got := mergeSPF(c[0], c[1]); got != c[2] {
			t.Errorf("%q + %q = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestMatchZone(t *testing.T) {
	zs := []Zone{{ID: "1", Name: "example.com"}, {ID: "2", Name: "dev.example.com"}}
	for host, want := range map[string]string{"example.com": "1", "a.example.com": "1", "x.dev.example.com": "2", "dev.example.com": "2", "badexample.com": ""} {
		got := ""
		if z := matchZone(zs, host); z != nil {
			got = z.ID
		}
		if got != want {
			t.Errorf("%s is in %q, want %q", host, got, want)
		}
	}
}

func TestStoreAddress(t *testing.T) {
	for want, in := range map[string]storeInput{
		"https://abc123.r2.cloudflarestorage.com/b":       {Kind: "r2", Account: "abc123", Bucket: "b"},
		"https://nyc3.digitaloceanspaces.com/b/iwos":      {Kind: "spaces", Region: "nyc3", Bucket: "b", Folder: "/iwos/"},
		"https://s3.eu-central-1.amazonaws.com/my.bucket": {Kind: "s3", Region: "eu-central-1", Bucket: "my.bucket"},
		"https://minio.example.com:9000/b":                {Kind: "other", Endpoint: "https://minio.example.com:9000/", Bucket: "b"},
	} {
		if got, err := in.address(); got != want || err != nil {
			t.Errorf("%+v: %q, %v", in, got, err)
		}
	}
	for _, in := range []storeInput{
		{Kind: "r2", Bucket: "b"}, {Kind: "s3", Bucket: "b"}, {Kind: "s3", Region: "x.evil.test/", Bucket: "b"}, {Kind: "spaces", Region: "nyc3"},
		{Kind: "spaces", Region: "nyc3", Bucket: "a/b"}, {Kind: "other", Endpoint: "https://u:p@h.test", Bucket: "b"}, {Kind: "ftp", Bucket: "b"},
	} {
		if got, err := in.address(); err == nil {
			t.Errorf("%+v was taken as %q", in, got)
		}
	}
}

func TestNotifyCheck(t *testing.T) {
	mail := notify{Host: "smtp.example.com", Port: 587, From: "a@example.com", To: "b@example.com"}
	for _, n := range []notify{{}, mail, {Discord: "https://discord.com/api/webhooks/1/x"}} {
		if err := n.check(); err != nil {
			t.Errorf("%+v: %v", n, err)
		}
	}
	bad := mail
	bad.To = "b@example.com\r\nBcc: c@example.com"
	for _, n := range []notify{bad, {Discord: "https://evil.test/api/webhooks/1/x"}, {Discord: "http://discord.com/api/webhooks/1/x"}, {Host: "smtp.example.com"}} {
		if n.check() == nil {
			t.Errorf("%+v was accepted", n)
		}
	}
}

// Changes to a server that is only watched are refused by the panel, before
// the agent refuses them too.
func TestWatchOnlyIsRefused(t *testing.T) {
	c := newPanel(t, nil)
	if _, err := c.p.db.Exec(`INSERT INTO servers(id,name,created_at,hello) VALUES('srv_a','old-box',1,'{"mode":"watch"}')`); err != nil {
		t.Fatal(err)
	}
	sv, err := c.p.server(context.Background(), "srv_a")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.p.manageable(sv); err == nil {
		t.Fatal("a watch-only server can be changed")
	}
	if _, err := c.p.addDomain(context.Background(), domainInput{Host: "a.example.com", ServerID: "srv_a", Kind: "port", Port: 3000, DNS: "manual"}); err == nil {
		t.Fatal("a watch-only server got a domain")
	}
}
