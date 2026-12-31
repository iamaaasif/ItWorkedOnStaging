package panel

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// moreAlerts covers what the lists of servers and apps don't show.
func (p *Panel) moreAlerts(ctx context.Context) ([]Alert, error) {
	out := []Alert{}
	plans, err := p.plans(ctx, "p.paused=0")
	if err != nil {
		return nil, err
	}
	covered := map[int64]bool{}
	for _, v := range plans {
		if v.Kind == "app" {
			covered[v.AppID] = true
		}
		if v.Error != "" {
			out = append(out, Alert{"error", "The backup of " + v.Name + " fails", v.Error, "/backups"})
		}
	}
	apps, err := p.apps(ctx, "a.deleted_at=0 AND a.environment='production' AND (a.live<>'' OR "+noReleases+")")
	if err != nil {
		return nil, err
	}
	for _, a := range apps {
		if !covered[a.ID] {
			out = append(out, Alert{"warning", a.Name + " has no backup schedule", "It is in production.", fmt.Sprintf("/apps/%d/backups", a.ID)})
		}
	}
	ds, err := p.domains(ctx, "1=1")
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		switch {
		case d.Until > 0 && d.Until < now()+7*86400:
			out = append(out, Alert{"error", "The certificate of " + d.Host + " runs out", fmt.Sprintf("On %s. Last try: %s", when(d.Until), d.CertErr), "/domains"})
		case d.Status == "failed" || d.Status == "conflict":
			out = append(out, Alert{"warning", d.Host + " isn't set up", d.Error, "/domains"})
		}
	}
	stores, err := p.stores(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range stores {
		if !s.KeySaved && limitOf(ctx) == 0 {
			out = append(out, Alert{"warning", "Save the recovery key of " + s.Name, "Without it, backups can't be read if this panel is lost.", "/backups"})
		}
	}
	mail, err := p.mailServers(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range mail {
		if m.Status == "failed" {
			out = append(out, Alert{"error", "Mail on " + m.Server + " has a problem", m.Error, "/mail"})
		}
	}
	sites, err := p.checkAlerts(ctx)
	if err != nil {
		return nil, err
	}
	updates, err := p.newsAlerts(ctx)
	return append(append(out, sites...), updates...), err
}

func (p *Panel) allAlerts(ctx context.Context) ([]Alert, error) {
	servers, err := p.servers(ctx, "")
	if err != nil {
		return nil, err
	}
	products, err := p.products(ctx)
	if err != nil {
		return nil, err
	}
	more, err := p.moreAlerts(ctx)
	if err != nil {
		return nil, err
	}
	return sortAlerts(append(alerts(servers, products, p.doState()), more...)), nil
}

func sortAlerts(l []Alert) []Alert {
	bad, warn := []Alert{}, []Alert{}
	for _, a := range l {
		if a.Level == "error" {
			bad = append(bad, a)
		} else {
			warn = append(warn, a)
		}
	}
	return append(bad, warn...)
}

// --- telling people

// notify is where alerts go besides the panel itself.
type notify struct {
	Discord string `json:"discord"` // webhook address
	Host    string `json:"host"`    // SMTP
	Port    int    `json:"port"`
	User    string `json:"user"`
	Pass    string `json:"pass"`
	From    string `json:"from"`
	To      string `json:"to"`
}

func (n notify) empty() bool { return n.Discord == "" && n.Host == "" }

func (p *Panel) notifySettings(ctx context.Context) (n notify, err error) {
	text, err := p.secret(ctx, "notify")
	if err == nil && text != "" {
		err = json.Unmarshal([]byte(text), &n)
	}
	return
}

func (p *Panel) handleNotify(w http.ResponseWriter, r *http.Request, s *session) error {
	n, err := p.notifySettings(r.Context())
	if err != nil {
		return err
	}
	has := n.Discord != ""
	n.Discord, n.Pass = "", "" // whoever has the webhook address can post there
	return reply(w, map[string]any{"settings": n, "discord": has})
}

func (n notify) check() error {
	if n.Discord != "" {
		u, err := url.Parse(n.Discord)
		if err != nil || u.Scheme != "https" || u.Host != "discord.com" && u.Host != "discordapp.com" || !strings.HasPrefix(u.Path, "/api/webhooks/") {
			return userErr(400, "The Discord address must look like https://discord.com/api/webhooks/….")
		}
	}
	if n.Host != "" && (!wire.ValidHost(n.Host) || n.Port < 1 || n.Port > 65535 || !wire.ValidAddress(n.From) || !wire.ValidAddress(n.To)) {
		return userErr(400, "For email, fill in the server, the port, and the addresses to send from and to.")
	}
	return nil
}

func (p *Panel) handleNotifySave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		notify
		KeepDiscord bool
		Code        string
	}](r)
	if err != nil {
		return err
	}
	if s.Role != "owner" {
		return userErr(http.StatusForbidden, "Only the owner can change this.")
	}
	old, err := p.notifySettings(r.Context())
	if err != nil {
		return err
	}
	n := in.notify
	n.Discord, n.Host = strings.TrimSpace(n.Discord), cleanHost(n.Host)
	if n.Discord == "" && in.KeepDiscord {
		n.Discord = old.Discord
	}
	if n.Pass == "" && n.Host == old.Host { // never sent to another server
		n.Pass = old.Pass
	}
	if err := n.check(); err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	b, _ := json.Marshal(n)
	if err := p.setSecret(r.Context(), "notify", string(b)); err != nil {
		return err
	}
	p.log(r, s, "alerts.save", "Alerts", fmt.Sprintf("Discord %t, email %t", n.Discord != "", n.Host != ""))
	return reply(w, nil)
}

func (p *Panel) handleNotifyTest(w http.ResponseWriter, r *http.Request, s *session) error {
	n, err := p.notifySettings(r.Context())
	if err != nil {
		return err
	}
	if n.empty() {
		return userErr(http.StatusConflict, "Add Discord or email first.")
	}
	if err := n.send(r.Context(), "Test from ItWorkedOnStaging", "Alerts will arrive here."); err != nil {
		return userErr(http.StatusBadGateway, sentence(err))
	}
	return reply(w, nil)
}

func (n notify) send(ctx context.Context, subject, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var errs []error
	if n.Discord != "" {
		if err := sendDiscord(ctx, n.Discord, "**"+noMarkdown.Replace(subject)+"**\n"+noMarkdown.Replace(text)); err != nil {
			errs = append(errs, fmt.Errorf("discord: %w", err))
		}
	}
	if n.Host != "" {
		if err := n.mail(ctx, subject, text); err != nil {
			errs = append(errs, fmt.Errorf("email: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Names and commit messages are somebody else's text. This keeps them from
// becoming links with another address, or formatting.
var noMarkdown = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "*", "\\*", "`", "\\`", "~", "\\~", "|", "\\|", "<", "\\<", ">", "\\>")

func sendDiscord(ctx context.Context, hook, text string) error {
	if r := []rune(text); len(r) > 1900 { // Discord takes 2000
		text = string(r[:1900]) + "…"
	}
	b, _ := json.Marshal(map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}})
	req, err := http.NewRequestWithContext(ctx, "POST", hook, bytes.NewReader(b))
	if err != nil {
		return errors.New("the address isn't valid")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("couldn't be reached") // the error itself holds the address
	}
	res.Body.Close()
	if res.StatusCode/100 != 2 {
		return errors.New("answered " + res.Status)
	}
	return nil
}

func (n notify) mail(ctx context.Context, subject, text string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(n.Host, fmt.Sprint(n.Port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	tc := &tls.Config{ServerName: n.Host}
	if n.Port == 465 {
		conn = tls.Client(conn, tc)
	}
	c, err := smtp.NewClient(conn, n.Host)
	if err != nil {
		return err
	}
	if n.Port != 465 {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the mail server doesn't offer encryption, so nothing was sent")
		}
		if err := c.StartTLS(tc); err != nil {
			return err
		}
	}
	if n.User != "" {
		if err := c.Auth(smtp.PlainAuth("", n.User, n.Pass, n.Host)); err != nil {
			return err
		}
	}
	if err := errors.Join(c.Mail(n.From), c.Rcpt(n.To)); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	one := strings.NewReplacer("\r", " ", "\n", " ")
	fmt.Fprintf(w, "From: ItWorkedOnStaging <%s>\r\nTo: <%s>\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@iwos>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
		n.From, n.To, mime.QEncoding.Encode("utf-8", one.Replace(subject)), time.Now().Format(time.RFC1123Z), base32id(20), strings.ReplaceAll(text, "\n", "\r\n"))
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// tellAlerts looks at the alerts each minute. One that lasts for two rounds is
// sent once, and once more when it is over.
func (p *Panel) tellAlerts(ctx context.Context) error {
	if time.Since(p.opened) < p.cfg.settle() { // servers need a moment to dial in again
		return nil
	}
	list, err := p.allAlerts(ctx)
	if err != nil {
		return err
	}
	for _, a := range list {
		if a.Level != "error" {
			continue
		}
		key := a.Link + "|" + strings.Map(func(r rune) rune { // a number that changes isn't news
			if r >= '0' && r <= '9' {
				return -1
			}
			return r
		}, a.Title)
		if _, err := p.db.ExecContext(ctx, "INSERT INTO alerts(key,title,text,since,seen) VALUES(?,?,?,?,?) ON CONFLICT DO UPDATE SET title=excluded.title,text=excluded.text,seen=excluded.seen",
			key, a.Title, a.Text, now(), now()); err != nil {
			return err
		}
	}
	type row struct{ key, title, text string }
	scan := func(r *sql.Rows, v *row) error { return r.Scan(&v.key, &v.title, &v.text) }
	settle := int64(p.cfg.settle().Seconds() / 2)
	fresh, err := rows(ctx, p.db, scan, "SELECT key,title,text FROM alerts WHERE told=0 AND seen>=? AND seen-since>=?", now()-5, settle)
	if err != nil {
		return err
	}
	over, err := rows(ctx, p.db, scan, "SELECT key,title,text FROM alerts WHERE told=1 AND seen<?", now()-5)
	if err != nil {
		return err
	}
	if len(fresh)+len(over) > 0 {
		n, err := p.notifySettings(ctx)
		if err != nil {
			return err
		}
		subject, text := "", ""
		for _, a := range fresh {
			subject, text = a.title, text+"🔴 "+a.title+". "+a.text+"\n"
		}
		for _, a := range over {
			if subject == "" {
				subject = "Solved: " + a.title
			}
			text += "🟢 Solved: " + a.title + "\n"
		}
		if m := len(fresh) + len(over); m > 1 {
			subject += fmt.Sprintf(" and %d more", m-1)
		}
		if !n.empty() {
			if err := n.send(ctx, subject, text); err != nil {
				return fmt.Errorf("alert not sent: %w", err) // tried again next time
			}
		}
		for _, a := range fresh {
			if _, err := p.db.ExecContext(ctx, "UPDATE alerts SET told=1 WHERE key=?", a.key); err != nil {
				return err
			}
		}
	}
	_, err = p.db.ExecContext(ctx, "DELETE FROM alerts WHERE seen<?", now()-5)
	return err
}

func (c Config) settle() time.Duration {
	if c.PrivateIPs { // a test
		return 0
	}
	return 2 * time.Minute
}
