package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// MailServer is what the panel knows about mail on one server. The agent gets
// all of it each time, so the two can't drift apart.
type MailServer struct {
	ServerID string           `json:"serverId"`
	Server   string           `json:"server"`
	Host     string           `json:"host"` // empty when the server only sends its own mail
	Relay    relay            `json:"relay"`
	Status   string           `json:"status"`
	Error    string           `json:"error"`
	Domains  []MailDomain     `json:"domains"`
	Boxes    []Mailbox        `json:"boxes"`
	Aliases  []wire.MailAlias `json:"aliases"`
}

// relay is a mail provider that outgoing mail goes through.
type relay struct {
	wire.MailRelay
	SPF string `json:"spf"` // what the provider wants in the SPF record, such as include:amazonses.com
}

type MailDomain struct {
	Domain string `json:"domain"`
	dkim   string
}

type Mailbox struct {
	Address string `json:"address"`
	QuotaMB int    `json:"quotaMB"`
	hash    string
}

func (p *Panel) mailServers(ctx context.Context) ([]MailServer, error) {
	list, err := rows(ctx, p.db, func(r *sql.Rows, m *MailServer) error {
		var box []byte
		m.Domains, m.Boxes, m.Aliases = []MailDomain{}, []Mailbox{}, []wire.MailAlias{}
		if err := r.Scan(&m.ServerID, &m.Server, &m.Host, &box, &m.Status, &m.Error); err != nil || box == nil {
			return err
		}
		text, err := p.vault.open(box, "relay:"+m.ServerID)
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(text), &m.Relay)
	}, "SELECT m.server_id,s.name,m.host,m.relay,m.status,m.error FROM mail_servers m JOIN servers s ON s.id=m.server_id WHERE "+inServers(ctx, "m.server_id")+" ORDER BY s.name")
	if err != nil {
		return nil, err
	}
	for i := range list {
		m := &list[i]
		if m.Domains, err = rows(ctx, p.db, func(r *sql.Rows, d *MailDomain) error { return r.Scan(&d.Domain, &d.dkim) }, "SELECT domain,dkim FROM mail_domains WHERE server_id=? ORDER BY domain", m.ServerID); err != nil {
			return nil, err
		}
		if m.Boxes, err = rows(ctx, p.db, func(r *sql.Rows, b *Mailbox) error { return r.Scan(&b.Address, &b.QuotaMB, &b.hash) }, "SELECT address,quota_mb,hash FROM mailboxes WHERE server_id=? ORDER BY address", m.ServerID); err != nil {
			return nil, err
		}
		if m.Aliases, err = rows(ctx, p.db, func(r *sql.Rows, a *wire.MailAlias) error {
			var to string
			if err := r.Scan(&a.From, &to); err != nil {
				return err
			}
			return json.Unmarshal([]byte(to), &a.To)
		}, "SELECT source,targets FROM mail_aliases WHERE server_id=? ORDER BY source", m.ServerID); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func (p *Panel) mailServer(ctx context.Context, server string) (*MailServer, error) {
	l, err := p.mailServers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range l {
		if l[i].ServerID == server {
			return &l[i], nil
		}
	}
	return nil, userErr(http.StatusConflict, "Mail isn't set up on that server.")
}

// mailOf finds the mail server that looks after an address or a domain.
func (p *Panel) mailOf(ctx context.Context, address string) (*MailServer, *MailDomain, error) {
	_, domain, ok := strings.Cut(address, "@")
	if !ok {
		domain = address
	}
	l, err := p.mailServers(ctx)
	if err != nil {
		return nil, nil, err
	}
	for i := range l {
		for j := range l[i].Domains {
			if l[i].Domains[j].Domain == domain {
				return &l[i], &l[i].Domains[j], nil
			}
		}
	}
	return nil, nil, userErr(http.StatusNotFound, "Add the domain "+domain+" to a mail server first.")
}

func (p *Panel) handleMail(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.mailServers(r.Context())
	if err != nil {
		return err
	}
	for i := range l {
		l[i].Relay.Password = ""
	}
	return reply(w, l)
}

// handleMailSetup turns a server into a mail server, or gives it a provider to
// send its own mail through.
func (p *Panel) handleMailSetup(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Host  string
		Relay relay
		Test  string
	}](r)
	if err != nil {
		return err
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	in.Host, in.Relay.Host = cleanHost(in.Host), cleanHost(in.Relay.Host)
	in.Relay.Test, in.Relay.SPF = "", strings.TrimSpace(in.Relay.SPF)
	old, err := p.mailServer(r.Context(), sv.ID)
	if err != nil {
		old = &MailServer{}
	}
	if in.Relay.Password == "" {
		in.Relay.Password = old.Relay.Password
	}
	if in.Host == "" && len(old.Domains) > 0 {
		return userErr(http.StatusConflict, "This server still has mail domains. Delete those first.")
	}
	if strings.ContainsAny(in.Relay.SPF, "\"\\\n") {
		return userErr(400, "The SPF part must look like include:amazonses.com.")
	}
	check := wire.MailSetup{Relay: in.Relay.MailRelay}
	check.Relay.Test = strings.TrimSpace(in.Test)
	if in.Host != "" {
		check.Server = &wire.MailServer{Host: in.Host, Cert: "x", Key: "x"}
	}
	if err := check.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	b, _ := json.Marshal(in.Relay)
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO mail_servers(server_id,host,relay) VALUES(?,?,?) ON CONFLICT DO UPDATE SET host=excluded.host,relay=excluded.relay",
		sv.ID, in.Host, p.vault.seal(string(b), "relay:"+sv.ID)); err != nil {
		return err
	}
	p.log(r, s, "mail.setup", sv.Name, in.Host)
	return p.replyMailJob(w, s.Name, "Set up mail on "+sv.Name, sv.ID, check.Relay.Test)
}

func (p *Panel) mailJob(who, title, server, test string) (*Job, error) {
	return p.start(Job{Kind: "mail", Title: title, ServerID: server, By: who},
		func(ctx context.Context, out func(wire.Progress)) error { return p.applyMail(ctx, server, test, out) })
}

func (p *Panel) replyMailJob(w http.ResponseWriter, who, title, server, test string) error {
	j, err := p.mailJob(who, title, server, test)
	if err != nil {
		return err
	}
	return reply(w, j)
}

func (p *Panel) applyMail(ctx context.Context, server, test string, out func(wire.Progress)) error {
	err := p.sendMailSetup(ctx, server, test, out)
	status, msg := "active", ""
	if err != nil {
		status, msg = "failed", err.Error()
	}
	_, e := p.db.Exec("UPDATE mail_servers SET status=?,error=? WHERE server_id=?", status, msg, server)
	return errors.Join(err, e)
}

func (p *Panel) sendMailSetup(ctx context.Context, server, test string, out func(wire.Progress)) error {
	done, err := p.turn(ctx, server) // so two quick changes arrive in order
	if err != nil {
		return err
	}
	defer done()
	m, err := p.mailServer(ctx, server)
	if err != nil {
		return err
	}
	set := wire.MailSetup{Relay: m.Relay.MailRelay}
	set.Relay.Test = test
	if m.Host != "" {
		if err := step(out, "Name of the server", func(line func(string)) error { return p.pointMailHost(ctx, m, line) }); err != nil {
			return err
		}
		set.Server = &wire.MailServer{Host: m.Host, Domains: []string{}, Boxes: []wire.Mailbox{}, Aliases: m.Aliases}
		if err := step(out, "Certificate", func(line func(string)) error {
			c, err := p.certificate(ctx, m.Host, line)
			set.Server.Cert, set.Server.Key = c.Cert, c.Key
			return err
		}); err != nil {
			return err
		}
		for _, d := range m.Domains {
			set.Server.Domains = append(set.Server.Domains, d.Domain)
		}
		for _, b := range m.Boxes {
			set.Server.Boxes = append(set.Server.Boxes, wire.Mailbox{Address: b.Address, Hash: b.hash, QuotaMB: b.QuotaMB})
		}
	}
	var got wire.MailApplied
	if err := p.call(ctx, server, wire.OpMailApply, set, &got, progress(out)); err != nil {
		return err
	}
	for d, key := range got.DKIM {
		if _, err := p.db.Exec("UPDATE mail_domains SET dkim=? WHERE domain=?", key, d); err != nil {
			return err
		}
	}
	return nil
}

// pointMailHost makes the mail server's own name lead to it.
func (p *Panel) pointMailHost(ctx context.Context, m *MailServer, line func(string)) error {
	return p.pointHost(ctx, m.ServerID, m.Host, "Pick another name for the mail server, or change that record in Cloudflare yourself.", line)
}

// pointHost makes a name lead straight to a server, without Cloudflare's proxy,
// which doesn't carry mail. It leaves records alone that the panel didn't make.
func (p *Panel) pointHost(ctx context.Context, server, host, advice string, line func(string)) error {
	ip, err := p.serverIP(ctx, server)
	if err != nil {
		return err
	}
	cf, err := p.cf(ctx)
	if err != nil {
		return err
	}
	z, err := cf.zoneOf(ctx, host)
	if err != nil {
		return err
	}
	if z == nil {
		return userErr(http.StatusConflict, host+" isn't in the connected Cloudflare account.")
	}
	l, err := cf.records(ctx, z.ID, host)
	if err != nil {
		return err
	}
	want := Record{Type: webRecord(ip), Name: host, Content: ip}
	for _, r := range l {
		if r.Type != "A" && r.Type != "AAAA" && r.Type != "CNAME" {
			continue
		}
		if r.Content == ip && !r.Proxied {
			return nil
		}
		if !r.ours() {
			return userErr(http.StatusConflict, fmt.Sprintf("%s already points to %s. Nothing was changed. %s", host, r.Content, advice))
		}
		want.ID = r.ID
	}
	line("Pointing " + host + " to " + ip)
	_, err = cf.put(ctx, z.ID, want)
	return err
}

func (p *Panel) handleMailDomainAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ ServerID, Domain string }](r)
	if err != nil {
		return err
	}
	in.Domain = cleanHost(in.Domain)
	if !wire.ValidHost(in.Domain) || strings.HasPrefix(in.Domain, "*") {
		return userErr(400, "That isn't a valid domain name.")
	}
	m, err := p.mailServer(r.Context(), in.ServerID)
	if err != nil {
		return err
	}
	if m.Host == "" {
		return userErr(http.StatusConflict, m.Server+" only sends its own mail. Give it a mail server name first.")
	}
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO mail_domains(domain,server_id,created_at) VALUES(?,?,?)", in.Domain, in.ServerID, now()); err != nil {
		return unique(err, in.Domain+" already gets its mail through the panel.")
	}
	p.log(r, s, "mail.domain.add", in.Domain, m.Server)
	return p.replyMailJob(w, s.Name, "Add mail for "+in.Domain, m.ServerID, "")
}

// handleMailbox adds a mailbox, or changes its password or size.
func (p *Panel) handleMailbox(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Address, Password string
		QuotaMB           int
	}](r)
	if err != nil {
		return err
	}
	in.Address = strings.ToLower(strings.TrimSpace(in.Address))
	if !wire.ValidAddress(in.Address) {
		return userErr(400, "Enter an address such as name@example.com.")
	}
	m, _, err := p.mailOf(r.Context(), in.Address)
	if err != nil {
		return err
	}
	if in.QuotaMB < 0 || in.QuotaMB > 10<<20 {
		return userErr(400, "The size limit must be 0 or more. 0 means no limit.")
	}
	i := slices.IndexFunc(m.Boxes, func(b Mailbox) bool { return b.Address == in.Address })
	hash, act := "", "mail.box.add"
	if i >= 0 {
		hash, act = m.Boxes[i].hash, "mail.box.edit"
	}
	if r.Method == http.MethodPost && i >= 0 {
		return userErr(http.StatusConflict, in.Address+" exists already.")
	}
	if in.Password != "" || i < 0 {
		if len(in.Password) < 10 {
			return userErr(400, "Use a password of at least 10 characters.")
		}
		b, err := bcrypt.GenerateFromPassword([]byte(in.Password), 10)
		if err != nil {
			return userErr(400, "That password is too long.")
		}
		hash = string(b)
	}
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO mailboxes(address,server_id,hash,quota_mb,created_at) VALUES(?,?,?,?,?) ON CONFLICT DO UPDATE SET hash=excluded.hash,quota_mb=excluded.quota_mb",
		in.Address, m.ServerID, hash, in.QuotaMB, now()); err != nil {
		return err
	}
	p.log(r, s, act, in.Address, "")
	return p.replyMailJob(w, s.Name, "Save the mailbox "+in.Address, m.ServerID, "")
}

func (p *Panel) handleMailAlias(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.MailAlias](r)
	if err != nil {
		return err
	}
	in.From = strings.ToLower(strings.TrimSpace(in.From))
	to := []string{}
	for _, t := range in.To {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			to = append(to, t)
		}
	}
	m, d, err := p.mailOf(r.Context(), in.From)
	if err != nil {
		return err
	}
	try := wire.MailSetup{Server: &wire.MailServer{Host: m.Host, Cert: "x", Key: "x", Domains: []string{d.Domain}, Aliases: []wire.MailAlias{{From: in.From, To: to}}}}
	if err := try.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	if slices.ContainsFunc(m.Boxes, func(b Mailbox) bool { return b.Address == in.From }) && !slices.Contains(to, in.From) {
		return userErr(http.StatusConflict, in.From+" is a mailbox. Add it to the list too, or its mail stops arriving there.")
	}
	b, _ := json.Marshal(to)
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO mail_aliases(source,server_id,targets) VALUES(?,?,?) ON CONFLICT DO UPDATE SET targets=excluded.targets", in.From, m.ServerID, string(b)); err != nil {
		return err
	}
	p.log(r, s, "mail.alias", in.From, strings.Join(to, ", "))
	return p.replyMailJob(w, s.Name, "Save the alias "+in.From, m.ServerID, "")
}

func (p *Panel) handleMailStatus(w http.ResponseWriter, r *http.Request, s *session) error {
	var st wire.MailStatus
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpMailStatus, nil, &st); err != nil {
		return err
	}
	return reply(w, st)
}

func (p *Panel) handleMailLogs(w http.ResponseWriter, r *http.Request, s *session) error {
	return p.streamLines(w, r, r.PathValue("sid"), wire.OpMailLogs, nil)
}

func (p *Panel) handleMailRetry(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ ID string }](r)
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpMailQueue, wire.MailQueue{Action: "retry", ID: in.ID}, nil); err != nil {
		return err
	}
	p.log(r, s, "mail.queue.retry", r.PathValue("sid"), in.ID)
	return reply(w, nil)
}

// --- DNS and deliverability

// mailCheck is one thing other mail servers look at.
type mailCheck struct {
	What  string `json:"what"`
	State string `json:"state"` // ok, missing, wrong or unknown
	Text  string `json:"text"`
	Type  string `json:"type,omitempty"` // the DNS record that is needed, if it is one
	Name  string `json:"name,omitempty"`
	Want  string `json:"want,omitempty"`
	prio  int
}

func (p *Panel) spfParts(ip string, m *MailServer) string {
	kind := "ip4:"
	if strings.Contains(ip, ":") {
		kind = "ip6:"
	}
	return strings.TrimSpace("mx " + kind + ip + " " + m.Relay.SPF)
}

// mergeSPF adds what is missing to an SPF record that is there already. A
// domain may have only one.
func mergeSPF(old, parts string) string {
	f := strings.Fields(old)
	at := len(f)
	if at > 1 && (strings.HasSuffix(f[at-1], "all") || strings.HasPrefix(f[at-1], "redirect=")) {
		at--
	}
	for _, w := range strings.Fields(parts) {
		if !slices.Contains(f, w) {
			f = slices.Insert(f, at, w)
			at++
		}
	}
	return strings.Join(f, " ")
}

func (p *Panel) checkMail(ctx context.Context, m *MailServer, d *MailDomain) ([]mailCheck, error) {
	ip, err := p.serverIP(ctx, m.ServerID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r := p.resolver()
	txt := func(name, prefix string) (string, bool) {
		l, _ := r.LookupTXT(ctx, name+".")
		for _, t := range l {
			if strings.HasPrefix(t, prefix) {
				return t, true
			}
		}
		return "", false
	}
	out := []mailCheck{}

	c := mailCheck{What: "Incoming mail (MX)", Type: "MX", Name: d.Domain, Want: m.Host, prio: 10, State: "missing", Text: "Mail for " + d.Domain + " has nowhere to go yet."}
	if l, _ := r.LookupMX(ctx, d.Domain+"."); len(l) > 0 {
		var hosts []string
		for _, x := range l {
			hosts = append(hosts, cleanHost(x.Host))
		}
		c.State, c.Text = "wrong", "Mail goes to "+strings.Join(hosts, ", ")+"."
		if len(hosts) == 1 && hosts[0] == m.Host {
			c.State, c.Text = "ok", "Mail comes to "+m.Host+"."
		} else if slices.Contains(hosts, m.Host) {
			c.Text = "Mail goes to " + strings.Join(hosts, ", ") + ", so some of it won't arrive here."
		}
	}
	out = append(out, c)

	c = mailCheck{What: "Allowed senders (SPF)", Type: "TXT", Name: d.Domain, Want: "v=spf1 " + p.spfParts(ip, m) + " ~all", State: "missing", Text: "No record says who may send for " + d.Domain + "."}
	if t, ok := txt(d.Domain, "v=spf1"); ok {
		c.State, c.Text = "ok", t
		if merged := mergeSPF(t, p.spfParts(ip, m)); merged != t {
			c.State, c.Want, c.Text = "wrong", merged, "This server isn't in the record: "+t
		}
	}
	out = append(out, c)

	c = mailCheck{What: "Signature (DKIM)", Type: "TXT", Name: wire.DKIMSelector + "._domainkey." + d.Domain, Want: d.dkim, State: "missing", Text: "The key that checks this server's signatures isn't published."}
	if t, ok := txt(c.Name, "v=DKIM1"); ok {
		c.State, c.Text = "ok", "The published key fits."
		if strings.ReplaceAll(t, " ", "") != strings.ReplaceAll(d.dkim, " ", "") {
			c.State, c.Text = "wrong", "Another key is published, so signatures fail."
		}
	}
	if d.dkim == "" {
		c.State, c.Text = "unknown", "The key is made once the mail server is set up."
	}
	out = append(out, c)

	c = mailCheck{What: "Policy (DMARC)", Type: "TXT", Name: "_dmarc." + d.Domain, Want: "v=DMARC1; p=quarantine", State: "missing", Text: "Gmail and Yahoo want one from anyone who sends in bulk."}
	if t, ok := txt(c.Name, "v=DMARC1"); ok {
		c.State, c.Text, c.Want = "ok", t, ""
	}
	out = append(out, c)

	c = mailCheck{What: "Server name", State: "wrong", Text: m.Host + " doesn't point to " + ip + "."}
	if l, _ := r.LookupHost(ctx, m.Host+"."); slices.Contains(l, ip) {
		c.State, c.Text = "ok", m.Host+" points to "+ip+"."
	}
	out = append(out, c)

	c = mailCheck{What: "Reverse name (PTR)", State: "wrong", Text: "The address " + ip + " doesn't name " + m.Host + ". On DigitalOcean it follows the droplet's name, so rename the droplet to " + m.Host + "."}
	if l, _ := r.LookupAddr(ctx, ip); slices.ContainsFunc(l, func(n string) bool { return cleanHost(n) == m.Host }) {
		c.State, c.Text = "ok", ip+" names "+m.Host+"."
	}
	out = append(out, c)

	c = mailCheck{What: "Way out (port 25)", State: "unknown", Text: "The server didn't answer."}
	var st wire.MailStatus
	if err := p.quick(ctx, m.ServerID, wire.OpMailStatus, nil, &st); err == nil {
		switch {
		case m.Relay.Host != "":
			c.State, c.Text = "ok", "Mail goes out through "+m.Relay.Host+"."
		case st.Port25:
			c.State, c.Text = "ok", "Other mail servers can be reached."
		default:
			c.State, c.Text = "wrong", "The network blocks outgoing mail, as DigitalOcean does. Set up a mail provider to send through, on a port such as 2525."
		}
	}
	out = append(out, c)

	if a := net.ParseIP(ip).To4(); a != nil {
		for _, zone := range []string{"zen.spamhaus.org", "bl.spamcop.net"} {
			c = mailCheck{What: "Blocklist " + zone, State: "ok", Text: "Not listed."}
			l, err := r.LookupHost(ctx, fmt.Sprintf("%d.%d.%d.%d.%s.", a[3], a[2], a[1], a[0], zone))
			var ne *net.DNSError
			switch {
			case len(l) > 0 && strings.HasPrefix(l[0], "127.255.255."):
				c.State, c.Text = "unknown", "The list doesn't answer questions from this network."
			case len(l) > 0:
				c.State, c.Text = "wrong", ip+" is listed, so mail may be refused. Ask to be removed at "+zone+"."
			case err != nil && !(errors.As(err, &ne) && ne.IsNotFound):
				c.State, c.Text = "unknown", "The list couldn't be asked."
			}
			out = append(out, c)
		}
	}
	return out, nil
}

func (p *Panel) handleMailCheck(w http.ResponseWriter, r *http.Request, s *session) error {
	m, d, err := p.mailOf(r.Context(), cleanHost(r.URL.Query().Get("domain")))
	if err != nil {
		return err
	}
	l, err := p.checkMail(r.Context(), m, d)
	if err != nil {
		return err
	}
	return reply(w, l)
}

// writeMailDNS publishes a domain's mail records. Where the domain gets its mail
// elsewhere now, that stays so unless takeover was confirmed.
func (p *Panel) writeMailDNS(ctx context.Context, domain string, takeover bool, line func(string)) error {
	m, d, err := p.mailOf(ctx, domain)
	if err != nil {
		return err
	}
	if d.dkim == "" {
		return userErr(http.StatusConflict, "The mail server isn't set up yet, so there is no signing key to publish.")
	}
	cf, err := p.cf(ctx)
	if err != nil {
		return err
	}
	z, err := cf.zoneOf(ctx, domain)
	if err != nil {
		return err
	}
	if z == nil {
		return userErr(http.StatusConflict, domain+" isn't in the connected Cloudflare account. Copy the records to where its DNS is.")
	}
	ip, err := p.serverIP(ctx, m.ServerID)
	if err != nil {
		return err
	}
	find := func(kind, name, prefix string) (l []Record, err error) {
		all, err := cf.records(ctx, z.ID, name)
		for _, r := range all {
			if r.Type == kind && strings.HasPrefix(strings.Trim(r.Content, `"`), prefix) {
				l = append(l, r)
			}
		}
		return
	}
	quote := func(s string) string { // one string in a TXT record holds 255 bytes
		var b []string
		for len(s) > 255 {
			b, s = append(b, `"`+s[:255]+`"`), s[255:]
		}
		return strings.Join(append(b, `"`+s+`"`), " ")
	}
	flat := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, `" "`, ""), `"`, "") }

	// Signing and permission first, so mail that arrives or leaves right after
	// the switch passes.
	name := wire.DKIMSelector + "._domainkey." + domain
	l, err := find("TXT", name, "")
	if err != nil {
		return err
	}
	if len(l) == 0 || flat(l[0].Content) != d.dkim {
		rec := Record{Type: "TXT", Name: name, Content: quote(d.dkim)}
		if len(l) > 0 {
			rec.ID = l[0].ID
		}
		if _, err := cf.put(ctx, z.ID, rec); err != nil {
			return err
		}
		line("Published the DKIM key")
	}
	if l, err = find("TXT", domain, "v=spf1"); err != nil {
		return err
	}
	spf := Record{Type: "TXT", Name: domain, Content: "v=spf1 " + p.spfParts(ip, m) + " ~all"}
	old := ""
	if len(l) > 0 {
		old = flat(l[0].Content)
		spf.ID, spf.Content = l[0].ID, mergeSPF(old, p.spfParts(ip, m))
	}
	if spf.Content != old {
		spf.Content = quote(spf.Content)
		if _, err := cf.put(ctx, z.ID, spf); err != nil {
			return err
		}
		line("SPF is now " + flat(spf.Content))
	}
	if l, err = find("TXT", "_dmarc."+domain, "v=DMARC1"); err != nil {
		return err
	}
	if len(l) == 0 {
		if _, err := cf.put(ctx, z.ID, Record{Type: "TXT", Name: "_dmarc." + domain, Content: `"v=DMARC1; p=quarantine"`}); err != nil {
			return err
		}
		line("Published a DMARC policy")
	}
	if l, err = find("MX", domain, ""); err != nil {
		return err
	}
	prio := 10
	mx := Record{Type: "MX", Name: domain, Content: m.Host, Priority: &prio}
	if len(l) == 1 && cleanHost(l[0].Content) == m.Host {
		return nil
	}
	for _, r := range l {
		if !takeover && !r.ours() {
			return &conflictErr{"Mail for " + domain + " goes to " + r.Content + " now, and still does. To move it here, use Move mail to this server."}
		}
	}
	if len(l) > 0 {
		mx.ID = l[0].ID
	}
	if _, err := cf.put(ctx, z.ID, mx); err != nil {
		return err
	}
	for i := 1; i < len(l); i++ {
		if err := cf.remove(ctx, z.ID, l[i].ID); err != nil {
			return err
		}
	}
	line("Mail for " + domain + " now comes to " + m.Host)
	return nil
}

func (p *Panel) handleMailDNS(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Domain string }](r)
	if err != nil {
		return err
	}
	in.Domain = cleanHost(in.Domain)
	did := []string{}
	err = p.writeMailDNS(r.Context(), in.Domain, false, func(l string) { did = append(did, l) })
	if len(did) > 0 {
		p.log(r, s, "mail.dns", in.Domain, strings.Join(did, "; "))
	}
	var c *conflictErr
	if errors.As(err, &c) {
		return userErr(http.StatusConflict, c.msg)
	}
	if err != nil {
		return err
	}
	return reply(w, did)
}

// --- confirmed changes

func previewMailTakeover(p *Panel, ctx context.Context, target string) (*Preview, error) {
	m, d, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Move mail for " + d.Domain + " here", Type: d.Domain, Verb: "Move mail", TwoFA: true, Goes: []string{}}
	l, _ := p.resolver().LookupMX(ctx, d.Domain+".")
	for _, x := range l {
		pv.Goes = append(pv.Goes, "The MX record to "+cleanHost(x.Host))
	}
	pv.Goes = append(pv.Goes, "New mail for "+d.Domain+" arriving anywhere but "+m.Server)
	pv.Notes = []string{fmt.Sprintf("%d mailboxes are ready here. Mail to any other address of %s is refused.", countBoxes(m, d.Domain), d.Domain),
		"Mail already in the old mailboxes is not copied.", "It can take hours until every sender uses the new record, so keep the old mailboxes for a few days."}
	return pv, nil
}

func countBoxes(m *MailServer, domain string) (n int) {
	for _, b := range m.Boxes {
		if strings.HasSuffix(b.Address, "@"+domain) {
			n++
		}
	}
	return
}

func runMailTakeover(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	m, d, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "mail", Title: "Move mail for " + d.Domain + " to " + m.Server, ServerID: m.ServerID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return step(out, "DNS", func(line func(string)) error { return p.writeMailDNS(ctx, d.Domain, true, line) })
	})
}

func previewBoxDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	m, _, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(m.Boxes, func(b Mailbox) bool { return b.Address == target }) {
		return nil, errNotFound
	}
	pv := &Preview{Title: "Delete the mailbox " + target, Type: target, Verb: "Delete mailbox", TwoFA: true, Goes: []string{"The mailbox " + target + " with all its mail"}}
	var st wire.MailStatus
	if err := p.quick(ctx, m.ServerID, wire.OpMailStatus, nil, &st); err != nil {
		return nil, err
	}
	if n := st.Usage[target]; n > 0 {
		pv.Goes[0] += " (about " + size(n) + ")"
	}
	pv.Notes = []string{"Mail sent to it from now on is refused.", fmt.Sprintf("Its mail stays on the server for %d days. Adding the same mailbox again in that time brings it back.", wire.TrashDays)}
	return pv, nil
}

func runBoxDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	m, _, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	if _, err := p.db.ExecContext(ctx, "DELETE FROM mailboxes WHERE address=?", target); err != nil {
		return nil, err
	}
	return p.mailJob(s.Name, "Delete the mailbox "+target, m.ServerID, "")
}

func previewAliasDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	m, _, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	for _, a := range m.Aliases {
		if a.From == target {
			return &Preview{Title: "Delete the alias " + target, Type: target, Verb: "Delete alias", Goes: []string{"Forwarding from " + target + " to " + strings.Join(a.To, ", ")}, Notes: []string{"No mail is deleted."}}, nil
		}
	}
	return nil, errNotFound
}

func runAliasDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	m, _, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	if _, err := p.db.ExecContext(ctx, "DELETE FROM mail_aliases WHERE source=?", target); err != nil {
		return nil, err
	}
	return p.mailJob(s.Name, "Delete the alias "+target, m.ServerID, "")
}

func previewMailDomainDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	m, d, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Stop mail for " + d.Domain, Type: d.Domain, Verb: "Delete mail domain", TwoFA: true}
	if n := countBoxes(m, d.Domain); n > 0 {
		pv.Block = fmt.Sprintf("%s still has %d mailboxes. Delete those first, one by one.", d.Domain, n)
		return pv, nil
	}
	pv.Goes = []string{"Mail for " + d.Domain + " on " + m.Server + ", and its aliases"}
	pv.Notes = []string{"Its DNS records stay in Cloudflare. Change the MX record there, or mail to this domain bounces."}
	return pv, nil
}

func runMailDomainDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	m, d, err := p.mailOf(ctx, target)
	if err != nil {
		return nil, err
	}
	for _, q := range []string{"DELETE FROM mail_aliases WHERE source LIKE '%@'||?", "DELETE FROM mail_domains WHERE domain=?"} {
		if _, err := p.db.ExecContext(ctx, q, d.Domain); err != nil {
			return nil, err
		}
	}
	return p.mailJob(s.Name, "Stop mail for "+d.Domain, m.ServerID, "")
}

func (p *Panel) queued(ctx context.Context, target string) (string, *wire.QueuedMail, error) {
	server, id, _ := strings.Cut(target, ":")
	if _, err := p.server(ctx, server); err != nil {
		return "", nil, err
	}
	var st wire.MailStatus
	if err := p.quick(ctx, server, wire.OpMailStatus, nil, &st); err != nil {
		return "", nil, err
	}
	for i := range st.Queue {
		if st.Queue[i].ID == id {
			return server, &st.Queue[i], nil
		}
	}
	return "", nil, userErr(http.StatusNotFound, "That mail isn't waiting any more.")
}

func previewQueueDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	_, q, err := p.queued(ctx, target)
	if err != nil {
		return nil, err
	}
	return &Preview{Title: "Delete a waiting mail", Type: q.ID, Verb: "Delete mail", Goes: []string{fmt.Sprintf("The mail from %s to %s, waiting since %s", q.From, q.To, when(q.At))},
		Notes: []string{"It is never delivered, and the sender isn't told."}}, nil
}

func runQueueDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	server, q, err := p.queued(ctx, target)
	if err != nil {
		return nil, err
	}
	return nil, p.quick(ctx, server, wire.OpMailQueue, wire.MailQueue{Action: "delete", ID: q.ID}, nil)
}
