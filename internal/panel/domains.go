package panel

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

type Domain struct {
	ID       int64  `json:"id"`
	Host     string `json:"host"`
	ServerID string `json:"serverId"`
	Server   string `json:"server"`
	Kind     string `json:"kind"` // app, port or redirect
	AppID    int64  `json:"appId"`
	App      string `json:"app"`
	Port     int    `json:"port"`
	Redirect string `json:"redirect"`
	KeepPath bool   `json:"keepPath"`
	Proxied  bool   `json:"proxied"`
	AuthUser string `json:"authUser"`
	NoIndex  bool   `json:"noIndex"`
	DNS      string `json:"dns"`
	Status   string `json:"status"` // pending, active, conflict or failed
	Error    string `json:"error"`
	Until    int64  `json:"until"` // of the certificate
	CertErr  string `json:"certError"`
	hash     string
	record   string
	takeover bool
}

func (p *Panel) domains(ctx context.Context, where string, args ...any) ([]Domain, error) {
	return rows(ctx, p.db, func(r *sql.Rows, d *Domain) error {
		return r.Scan(&d.ID, &d.Host, &d.ServerID, &d.Server, &d.Kind, &d.AppID, &d.App, &d.Port, &d.Redirect, &d.KeepPath, &d.Proxied, &d.AuthUser, &d.hash,
			&d.NoIndex, &d.DNS, &d.takeover, &d.record, &d.Status, &d.Error, &d.Until, &d.CertErr)
	}, `SELECT d.id,d.host,d.server_id,s.name,d.kind,d.app_id,coalesce(a.name,''),d.port,d.redirect,d.keep_path,d.proxied,d.auth_user,d.auth_hash,
		d.no_index,d.dns,d.takeover,d.record_id,d.status,d.error,coalesce(c.until,0),coalesce(c.error,'')
		FROM domains d JOIN servers s ON s.id=d.server_id LEFT JOIN apps a ON a.id=d.app_id LEFT JOIN certs c ON c.host=d.host
		WHERE (`+where+`) AND (`+inServers(ctx, "d.server_id")+` OR d.app_id<>0 AND `+inApps(ctx, "d.app_id")+`) ORDER BY d.host`, args...)
}

func (p *Panel) domain(ctx context.Context, id int64) (*Domain, error) {
	l, err := p.domains(ctx, "d.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &l[0], nil
}

// handleDomains also lists what App Platform serves, which is only shown.
func (p *Panel) handleDomains(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.domains(r.Context(), "1=1")
	if err != nil {
		return err
	}
	type platform struct {
		Host  string `json:"host"`
		App   string `json:"app"`
		AppID string `json:"appId"`
	}
	ext := []platform{}
	for _, a := range p.doFor(r.Context()).Apps {
		for _, d := range a.Spec.Domains {
			ext = append(ext, platform{d.Domain, a.Spec.Name, a.ID})
		}
	}
	return reply(w, map[string]any{"domains": l, "platform": ext})
}

type domainInput struct {
	Host     string `json:"host"`
	ServerID string `json:"serverId"`
	Kind     string `json:"kind"`
	AppID    int64  `json:"appId"`
	Port     int    `json:"port"`
	Redirect string `json:"redirect"`
	KeepPath bool   `json:"keepPath"`
	Proxied  bool   `json:"proxied"`
	AuthUser string `json:"authUser"`
	AuthPass string `json:"authPass"` // empty keeps the one there is
	NoIndex  bool   `json:"noIndex"`
	DNS      string `json:"dns"`
}

func cleanHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// check fills in what follows from the rest, and returns the password's hash.
func (p *Panel) checkDomain(ctx context.Context, in *domainInput, old *Domain) (hash string, err error) {
	in.Host, in.Redirect, in.AuthUser = cleanHost(in.Host), strings.TrimSpace(in.Redirect), strings.TrimSpace(in.AuthUser)
	site := wire.Site{Host: in.Host, Kind: in.Kind, Port: in.Port, Redirect: in.Redirect, AuthUser: in.AuthUser, AuthHash: "x"}
	if in.Kind == "app" {
		a, err := p.app(ctx, in.AppID)
		if err != nil || a.Deleted != 0 {
			return "", userErr(400, "Pick an app.")
		}
		in.ServerID, in.Port, in.Redirect, site.App = a.ServerID, 0, "", &a.Spec
		ctx = noLimit(ctx)
	} else {
		in.AppID = 0
	}
	if err := site.Validate(); err != nil {
		return "", userErr(400, sentence(err))
	}
	if in.DNS != "auto" && in.DNS != "manual" {
		return "", userErr(400, "Pick who looks after the DNS record.")
	}
	if in.DNS == "manual" {
		in.Proxied = false
	}
	sv, err := p.server(ctx, in.ServerID)
	if err != nil {
		return "", userErr(400, "Pick a server.")
	}
	if err := p.manageable(sv); err != nil {
		return "", err
	}
	switch {
	case in.AuthUser == "":
	case in.AuthPass != "":
		b, err := bcrypt.GenerateFromPassword([]byte(in.AuthPass), 10)
		if err != nil {
			return "", userErr(400, "That password is too long.")
		}
		hash = string(b)
	case old != nil && old.hash != "":
		hash = old.hash
	default:
		return "", userErr(400, "Set a password too.")
	}
	return hash, nil
}

// manageable refuses changes on servers that are only watched.
func (p *Panel) manageable(sv *Server) error {
	if sv.Hello.Mode == wire.ModeWatch {
		return userErr(http.StatusConflict, sv.Name+" is watch-only, so the panel changes nothing on it. Allow changes on its page first.")
	}
	if sv.Destroyed != 0 {
		return userErr(http.StatusConflict, sv.Name+" was destroyed.")
	}
	return nil
}

func (p *Panel) addDomain(ctx context.Context, in domainInput) (int64, error) {
	hash, err := p.checkDomain(ctx, &in, nil)
	if err != nil {
		return 0, err
	}
	res, err := p.db.ExecContext(ctx, `INSERT INTO domains(host,server_id,kind,app_id,port,redirect,keep_path,proxied,auth_user,auth_hash,no_index,dns,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.Host, in.ServerID, in.Kind, in.AppID, in.Port, in.Redirect, in.KeepPath, in.Proxied, in.AuthUser, hash, in.NoIndex, in.DNS, now())
	if err != nil {
		return 0, unique(err, in.Host+" is already used in the panel.")
	}
	return res.LastInsertId()
}

func (p *Panel) handleDomainAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[domainInput](r)
	if err != nil {
		return err
	}
	id, err := p.addDomain(r.Context(), in)
	if err != nil {
		return err
	}
	p.log(r, s, "domain.add", cleanHost(in.Host), in.Kind)
	return p.replyDomainJob(w, s.Name, id)
}

func (p *Panel) handleDomainEdit(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	d, err := p.domain(r.Context(), id)
	if err != nil {
		return err
	}
	in, err := decode[domainInput](r)
	if err != nil {
		return err
	}
	in.Host = d.Host
	hash, err := p.checkDomain(r.Context(), &in, d)
	if err != nil {
		return err
	}
	if in.ServerID != d.ServerID {
		return userErr(http.StatusConflict, "To move a domain to another server, remove it here and add it again there.")
	}
	if _, err := p.db.ExecContext(r.Context(), `UPDATE domains SET kind=?,app_id=?,port=?,redirect=?,keep_path=?,proxied=?,auth_user=?,auth_hash=?,no_index=?,dns=?,status='pending',error='' WHERE id=?`,
		in.Kind, in.AppID, in.Port, in.Redirect, in.KeepPath, in.Proxied, in.AuthUser, hash, in.NoIndex, in.DNS, id); err != nil {
		return err
	}
	p.log(r, s, "domain.edit", d.Host, in.Kind)
	return p.replyDomainJob(w, s.Name, id)
}

func (p *Panel) handleDomainRetry(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if _, err := p.domain(r.Context(), id); err != nil {
		return err
	}
	return p.replyDomainJob(w, s.Name, id)
}

func (p *Panel) replyDomainJob(w http.ResponseWriter, who string, id int64) error {
	d, err := p.domain(p.ctx, id)
	if err != nil {
		return err
	}
	j, err := p.start(Job{Kind: "domain", Title: "Set up " + d.Host, AppID: 0, ServerID: d.ServerID, By: who},
		func(ctx context.Context, out func(wire.Progress)) error { return p.setupDomain(ctx, id, out) })
	if err != nil {
		return err
	}
	return reply(w, j)
}

// conflictErr is a DNS record that is there already and isn't ours.
type conflictErr struct{ msg string }

func (e *conflictErr) Error() string { return e.msg }

// step runs one named part of a panel job.
func step(out func(wire.Progress), name string, fn func(line func(string)) error) error {
	out(wire.Progress{Step: name})
	if err := fn(func(l string) { out(wire.Progress{Step: name, Line: l}) }); err != nil {
		return err
	}
	out(wire.Progress{Step: name, Done: true})
	return nil
}

// setupDomain makes a domain work: certificate, then site, then DNS. In that
// order a site that moves here is ready before its first visitor arrives.
func (p *Panel) setupDomain(ctx context.Context, id int64, out func(wire.Progress)) error {
	d, err := p.domain(ctx, id)
	if err != nil {
		return err
	}
	err = p.applyDomain(ctx, d, out)
	status, msg := "active", ""
	if err != nil {
		status, msg = "failed", err.Error()
		var c *conflictErr
		if errors.As(err, &c) {
			status = "conflict"
		}
	}
	if _, e := p.db.Exec("UPDATE domains SET status=?,error=? WHERE id=?", status, msg, id); e != nil {
		return errors.Join(err, e)
	}
	p.bus.publish("domain", id)
	return err
}

func (p *Panel) site(ctx context.Context, d *Domain) (wire.Site, error) {
	s := wire.Site{Host: d.Host, Kind: d.Kind, Port: d.Port, Redirect: d.Redirect, KeepPath: d.KeepPath, AuthUser: d.AuthUser, AuthHash: d.hash, NoIndex: d.NoIndex, Proxied: d.Proxied}
	if d.Kind == "app" {
		a, err := p.app(ctx, d.AppID)
		if err != nil {
			return s, err
		}
		s.App = &a.Spec
	}
	return s, nil
}

func (p *Panel) applyDomain(ctx context.Context, d *Domain, out func(wire.Progress)) error {
	if err := p.ensureStack(ctx, d.ServerID, wire.Stack{Nginx: true}, out); err != nil {
		return err
	}
	site, err := p.site(ctx, d)
	if err != nil {
		return err
	}
	if d.DNS == "auto" {
		if err := p.checkRecord(ctx, d); err != nil {
			return err
		}
		if err := step(out, "Certificate", func(line func(string)) error {
			c, err := p.certificate(ctx, d.Host, line)
			site.Cert, site.Key = c.Cert, c.Key
			return err
		}); err != nil {
			return err
		}
	}
	if err := step(out, "Web server", func(line func(string)) error {
		return p.quick(ctx, d.ServerID, wire.OpSiteApply, site, nil)
	}); err != nil {
		return err
	}
	if d.DNS != "auto" {
		say := "It answers without HTTPS, because the panel gets certificates through Cloudflare DNS."
		var have wire.Stack
		if p.quick(ctx, d.ServerID, wire.OpStackInfo, nil, &have) == nil && have.Caddy && !strings.HasPrefix(d.Host, "*.") {
			say = "Caddy on the server gets the certificate by itself once it does, unless the Caddyfile turns that off."
		}
		out(wire.Progress{Step: "DNS", Line: "Point " + d.Host + " at the server yourself. " + say, Done: true})
		return nil
	}
	return step(out, "DNS", func(line func(string)) error { return p.pointRecord(ctx, d, line) })
}

// public reports whether visitors can reach an address from the internet.
// 100.64.0.0/10 is what VPNs such as Tailscale and some providers hand out.
func public(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !slices.ContainsFunc(notPublic, func(n netip.Prefix) bool { return n.Contains(a) })
}

// The IPv6 ones carry an IPv4 address inside, which can be a private one.
var notPublic = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("::/96")}

// serverIP is the public address of a server.
func (p *Panel) serverIP(ctx context.Context, id string) (string, error) {
	sv, err := p.server(noLimit(ctx), id)
	if err != nil {
		return "", err
	}
	ip := sv.IP
	if sv.Droplet != nil {
		for _, n := range sv.Droplet.Networks.V4 {
			if n.Type == "public" {
				ip = n.IP
			}
		}
	}
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "", userErr(http.StatusConflict, "The server's address isn't known yet.")
	}
	if !public(a) && !p.cfg.PrivateIPs {
		return "", userErr(http.StatusConflict, "The panel only knows a private address of "+sv.Name+", so it can't point a domain at it. Connect DigitalOcean, or look after the record yourself.")
	}
	return ip, nil
}

func webRecord(ip string) string {
	if strings.Contains(ip, ":") {
		return "AAAA"
	}
	return "A"
}

// theirs finds records on a name that would clash with ours.
func (p *Panel) theirs(ctx context.Context, d *Domain) (cf cfClient, z *Zone, clash []Record, mine *Record, err error) {
	if cf, err = p.cf(ctx); err != nil {
		return
	}
	if z, err = cf.zoneOf(ctx, strings.TrimPrefix(d.Host, "*.")); err != nil {
		return
	}
	if z == nil {
		err = userErr(http.StatusConflict, d.Host+" isn't in the connected Cloudflare account.")
		return
	}
	l, err := cf.records(ctx, z.ID, d.Host)
	if err != nil {
		return
	}
	for i, r := range l {
		if r.Type != "A" && r.Type != "AAAA" && r.Type != "CNAME" {
			continue
		}
		if r.ID == d.record || r.ours() {
			if mine == nil {
				mine = &l[i]
				continue
			}
		}
		clash = append(clash, r)
	}
	return
}

func (p *Panel) checkRecord(ctx context.Context, d *Domain) error {
	_, _, clash, _, err := p.theirs(ctx, d)
	if err != nil {
		return err
	}
	if len(clash) > 0 && !d.takeover {
		return &conflictErr{fmt.Sprintf("%s already points to %s. Nothing was changed; confirm on the Domains page to replace that record.", d.Host, clash[0].Content)}
	}
	return nil
}

func (p *Panel) pointRecord(ctx context.Context, d *Domain, line func(string)) error {
	ip, err := p.serverIP(ctx, d.ServerID)
	if err != nil {
		return err
	}
	cf, z, clash, mine, err := p.theirs(ctx, d)
	if err != nil {
		return err
	}
	if len(clash) > 0 && !d.takeover {
		return p.checkRecord(ctx, d)
	}
	want := Record{Type: webRecord(ip), Name: d.Host, Content: ip, Proxied: d.Proxied}
	if mine == nil && len(clash) > 0 { // change the first in place, so the name never goes missing
		mine, clash = &clash[0], clash[1:]
	}
	if mine != nil {
		want.ID = mine.ID
	}
	id, err := cf.put(ctx, z.ID, want)
	if err != nil {
		return err
	}
	for _, r := range clash {
		if err := cf.remove(ctx, z.ID, r.ID); err != nil {
			return err
		}
	}
	line(d.Host + " points to " + ip)
	_, err = p.db.ExecContext(ctx, "UPDATE domains SET record_id=?, takeover=0 WHERE id=?", id, d.ID)
	return err
}

// reapply writes an app's sites again after its settings changed.
func (p *Panel) reapply(ctx context.Context, app int64) error {
	l, err := p.domains(ctx, "d.app_id=? AND d.status='active'", app)
	if err != nil {
		return err
	}
	for i := range l {
		s, err := p.site(ctx, &l[i])
		if err != nil {
			return err
		}
		if l[i].DNS == "auto" {
			c, _, err := p.savedCert(ctx, l[i].Host)
			if err != nil {
				return err
			}
			s.Cert, s.Key = c.Cert, c.Key
		}
		if err := p.quick(ctx, l[i].ServerID, wire.OpSiteApply, s, nil); err != nil {
			return err
		}
	}
	return nil
}

func targetID(target string) int64 { id, _ := strconv.ParseInt(target, 10, 64); return id }

// --- confirmed changes

func previewTakeover(p *Panel, ctx context.Context, target string) (*Preview, error) {
	d, err := p.domain(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	_, _, clash, _, err := p.theirs(ctx, d)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Point " + d.Host + " here", Type: d.Host, Verb: "Replace the record", TwoFA: true, Goes: []string{}}
	for _, r := range clash {
		pv.Goes = append(pv.Goes, fmt.Sprintf("The %s record %s to %s", r.Type, r.Name, r.Content))
	}
	if len(clash) == 0 {
		pv.Block = "Nothing is in the way any more. Try again from the Domains page."
	}
	pv.Notes = []string{"Visitors go to " + d.Server + " from then on. The certificate and site are set up first.", "To go back, set the old value again in Cloudflare; it is written in the audit log."}
	return pv, nil
}

func runTakeover(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	d, err := p.domain(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	if _, err := p.db.ExecContext(ctx, "UPDATE domains SET takeover=1 WHERE id=?", d.ID); err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "domain", Title: "Point " + d.Host + " to " + d.Server, ServerID: d.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error { return p.setupDomain(ctx, d.ID, out) })
}

func previewDomainRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	d, err := p.domain(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Remove " + d.Host, Type: d.Host, Verb: "Remove domain", TwoFA: d.Status == "active",
		Goes: []string{"The site on " + d.Host + ", so visitors get an error"}, Notes: []string{"The app and its files stay as they are."}}
	if d.Until > 0 {
		pv.Goes = append(pv.Goes, "Its certificate")
	}
	if d.record != "" {
		pv.Goes = append(pv.Goes, "The DNS record of "+d.Host+" in Cloudflare")
	}
	pv.Notes = append(pv.Notes, "You can add it again any time; a DNS change can take a few minutes to reach everyone.")
	return pv, nil
}

func runDomainRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	d, err := p.domain(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	return nil, p.dropDomain(ctx, d)
}

func (p *Panel) dropDomain(ctx context.Context, d *Domain) error {
	if d.record != "" {
		cf, z, _, mine, err := p.theirs(ctx, d)
		if err != nil {
			return err
		}
		if mine != nil && mine.ID == d.record {
			if err := cf.remove(ctx, z.ID, mine.ID); err != nil {
				return err
			}
		}
	}
	sv, err := p.server(noLimit(ctx), d.ServerID)
	if err != nil {
		return err
	}
	if sv.Destroyed == 0 {
		if err := p.quick(ctx, d.ServerID, wire.OpSiteRemove, wire.SiteRef{Host: d.Host}, nil); err != nil {
			return err
		}
	}
	if _, err := p.db.ExecContext(ctx, "DELETE FROM domains WHERE id=?", d.ID); err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, "DELETE FROM certs WHERE host=? AND host NOT IN (SELECT host FROM mail_servers)", d.Host)
	return err
}
