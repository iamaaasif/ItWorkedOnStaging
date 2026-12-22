//go:build box

package agent

import (
	"os"
	"strings"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Runs against CyberPanel's own code; see test/cyberpanel.sh.
func TestCyberPanel(t *testing.T) {
	if os.Getenv("IWOS_CYBERPANEL") == "" {
		t.Skip("only with CyberPanel, through test/cyberpanel.sh")
	}
	b := newBox(t)
	token := strings.TrimSpace(readFile("/root/token"))
	old := token == "" // 2.x doesn't show it, so admin's password is used
	if old {
		token = "Hunter2-long"
	}
	b.sh("rm -f /root/dns-ok; mkdir -p /var/lib/iwos-agent")
	defer b.sh("rm -f /var/lib/iwos-agent/mode /var/lib/iwos-agent/cyberpanel.json")
	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeWatch}, nil)

	// --- nothing works before it is connected, and a wrong token isn't kept
	b.refused(wire.OpCyberSites, nil, "isn't connected")
	b.refused(wire.OpCyberBoxSave, wire.CyberBox{Address: "a@shop.example.com", Password: "long enough", New: true}, "isn't connected")
	b.refused(wire.OpCyberConnect, wire.CyberConnect{Token: "Basic cp_api_v1_" + strings.Repeat("x", 64)}, "didn't accept")
	b.refused(wire.OpCyberConnect, wire.CyberConnect{Token: "not the password"}, "didn't accept")
	var st wire.CyberStatus
	if b.must(wire.OpCyber, nil, &st); !st.Found || st.Connected || strings.HasPrefix(st.Version, "2.") != old {
		t.Fatalf("%+v", st)
	}
	b.must(wire.OpCyberConnect, wire.CyberConnect{Token: token}, nil)
	if b.must(wire.OpCyber, nil, &st); !st.Connected || strings.TrimSpace(b.sh("stat -c %a /var/lib/iwos-agent/cyberpanel.json")) != "600" {
		t.Fatalf("%+v", st)
	}
	b.refused(wire.OpSiteApply, map[string]any{}, "watch-only") // only CyberPanel's own actions got through

	// --- sites
	sites := func() (m map[string]wire.CyberSite, l wire.CyberSites) {
		b.must(wire.OpCyberSites, nil, &l)
		m = map[string]wire.CyberSite{}
		for _, s := range l.Sites {
			m[s.Domain] = s
			for _, c := range s.Children {
				m[c.Domain] = c
			}
		}
		return
	}
	if _, l := sites(); len(l.Packages) != 1 || l.Packages[0] != "Default" || len(l.PHP) != 1 || l.PHP[0] != "8.3" {
		t.Fatalf("%+v", l)
	}
	add := wire.CyberSiteAdd{Domain: "shop.example.com", Package: "Default", PHP: "8.3", Email: "owner@example.com"}
	log := b.must(wire.OpCyberSiteAdd, add, nil)
	t.Log(log)
	if m, _ := sites(); m["shop.example.com"].State != "Active" || m["shop.example.com"].Cert.Until == 0 || m["shop.example.com"].Cert.Public {
		t.Fatalf("%+v", m)
	}
	if !strings.Contains(log, "browsers don't trust") {
		t.Fatal(log)
	}
	b.sh("test -d /home/shop.example.com/public_html && test -f /usr/local/lsws/conf/vhosts/shop.example.com/vhost.conf")
	b.refused(wire.OpCyberSiteAdd, add, "already exists")
	bad := add
	bad.Domain, bad.Package = "two.example.com", "Nope"
	b.refused(wire.OpCyberSiteAdd, bad, "")
	t.Log(b.must(wire.OpCyberSiteAdd, wire.CyberSiteAdd{Domain: "blog.example.com", Parent: "shop.example.com", PHP: "8.3"}, nil))
	if m, _ := sites(); len(m["shop.example.com"].Children) != 1 {
		t.Fatalf("%+v", m)
	}
	for i := range 11 { // the list comes in pages of ten
		add.Domain = "site" + string(rune('a'+i)) + ".example.com"
		b.must(wire.OpCyberSiteAdd, add, nil)
	}
	if _, l := sites(); len(l.Sites) != 12 {
		t.Fatalf("%d sites", len(l.Sites))
	}

	// --- certificates
	why := "SSL issuance failed"
	if old { // it says yes to a self-signed one
		why = ""
	}
	b.refused(wire.OpCyberSSL, wire.CyberDomain{Domain: "shop.example.com"}, why)
	b.sh("touch /root/dns-ok")
	var c wire.CyberCert
	if b.must(wire.OpCyberSSL, wire.CyberDomain{Domain: "shop.example.com"}, &c); !c.Public {
		t.Fatalf("%+v", c)
	}

	// --- mailboxes
	boxes := func(d string) (l []wire.CyberBox) {
		b.must(wire.OpCyberBoxes, wire.CyberDomain{Domain: d}, &l)
		return
	}
	if l := boxes("shop.example.com"); len(l) != 0 {
		t.Fatalf("%+v", l)
	}
	amy := wire.CyberBox{Address: "amy@shop.example.com", Password: `pa"ss 'w(o)rd <1>&`, New: true}
	b.must(wire.OpCyberBoxSave, amy, nil)
	b.refused(wire.OpCyberBoxSave, amy, "already exists")
	stored := func() string {
		return b.sh(`mariadb -pSLTUIUxqhulwsh cyberpanel -Ne "SELECT password FROM e_users WHERE email='amy@shop.example.com'"`)
	}
	check := func(pw string) bool {
		os.WriteFile("/tmp/pw", []byte(pw), 0o600)
		os.WriteFile("/tmp/hash", []byte(strings.TrimPrefix(strings.TrimSpace(stored()), "{CRYPT}")), 0o600)
		return strings.TrimSpace(b.sh(`/usr/local/CyberCP/bin/python -c "import bcrypt;print(bcrypt.checkpw(open('/tmp/pw','rb').read(),open('/tmp/hash','rb').read()))"`)) == "True"
	}
	if l := boxes("shop.example.com"); len(l) != 1 || l[0].Address != amy.Address || !check(amy.Password) {
		t.Fatalf("%+v", l)
	}
	amy.New, amy.Password = false, "another password"
	b.must(wire.OpCyberBoxSave, amy, nil)
	if !check(amy.Password) {
		t.Fatal("the password didn't change")
	}
	for _, pw := range []string{"with $dollar 1", "semi;colon 123", "short"} {
		b.refused(wire.OpCyberBoxSave, wire.CyberBox{Address: amy.Address, Password: pw}, "password")
	}
	b.refused(wire.OpCyberBoxSave, wire.CyberBox{Address: "ghost@shop.example.com", Password: "another password"}, "")
	b.must(wire.OpCyberBoxDelete, wire.CyberBox{Address: amy.Address}, nil)
	if l := boxes("shop.example.com"); len(l) != 0 {
		t.Fatalf("%+v", l)
	}

	// --- deleting
	b.must(wire.OpCyberSiteDelete, wire.CyberDomain{Domain: "blog.example.com", Child: true}, nil)
	b.must(wire.OpCyberSiteDelete, wire.CyberDomain{Domain: "shop.example.com"}, nil)
	if m, _ := sites(); m["shop.example.com"].Domain != "" || m["blog.example.com"].Domain != "" || m["sitea.example.com"].Domain == "" {
		t.Fatalf("%+v", m)
	}
	b.refused(wire.OpCyberSiteDelete, wire.CyberDomain{Domain: "a.example.com; reboot"}, "enter a domain")

	// --- something else on its port isn't trusted, and the door can be shut
	b.sh("cp -p /usr/local/lscp/conf/cert.pem /root/cert.bak; openssl req -x509 -nodes -newkey rsa:2048 -subj /CN=cp.example -keyout /dev/null -out /usr/local/lscp/conf/cert.pem 2>/dev/null")
	b.refused(wire.OpCyberSites, nil, "another certificate")
	b.sh("cp -p /root/cert.bak /usr/local/lscp/conf/cert.pem")
	b.sh(`cd /usr/local/CyberCP && mariadb -pSLTUIUxqhulwsh cyberpanel -e "UPDATE loginSystem_administrator SET api=0"`)
	b.refused(wire.OpCyberSites, nil, "API access is on")
	b.sh(`cd /usr/local/CyberCP && mariadb -pSLTUIUxqhulwsh cyberpanel -e "UPDATE loginSystem_administrator SET api=1, twoFA=1, secretKey='JBSWY3DPEHPK3PXP'"`)
	if !old {
		b.refused(wire.OpCyberSites, nil, "two-factor")
	}
	b.sh(`cd /usr/local/CyberCP && mariadb -pSLTUIUxqhulwsh cyberpanel -e "UPDATE loginSystem_administrator SET twoFA=0"`)
	b.must(wire.OpCyberDisconnect, nil, nil)
	b.refused(wire.OpCyberSites, nil, "isn't connected")
}
