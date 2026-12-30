package panel

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Uptime checks: the panel opens a site as a visitor would, and says so when
// it doesn't answer. Nothing runs on the servers for it.

const (
	maxChecks    = 200
	checkTimeout = 15 * time.Second
	checkAgain   = 30 // seconds until the second look, which has the last word
	checkBody    = 1 << 20
)

// SiteCheck is one address that is looked at.
type SiteCheck struct {
	ID        int64  `json:"id"`
	URL       string `json:"url"`
	Host      string `json:"host"`
	Every     int64  `json:"every"`
	Want      string `json:"want"` // text that has to be in the page
	Paused    bool   `json:"paused"`
	LastAt    int64  `json:"lastAt"`
	Ms        int64  `json:"ms"`
	Fails     int64  `json:"-"`
	DownSince int64  `json:"downSince"`
	Down      bool   `json:"down"`
	Error     string `json:"error"`
	CertUntil int64  `json:"certUntil"`
	Day       share  `json:"day"`
	Month     share  `json:"month"`
}

// share is how many looks there were, and how many found it down.
type share struct {
	N   int64 `json:"n"`
	Bad int64 `json:"bad"`
}

// inChecks gives limited people the checks of the domains that they see.
func inChecks(ctx context.Context) string {
	if limitOf(ctx) == 0 {
		return "1=1"
	}
	return "c.host IN (SELECT d.host FROM domains d WHERE " + inServers(ctx, "d.server_id") + " OR d.app_id<>0 AND " + inApps(ctx, "d.app_id") + ")"
}

func (p *Panel) checks(ctx context.Context, where string, args ...any) ([]SiteCheck, error) {
	t := now()
	return rows(ctx, p.db, func(r *sql.Rows, c *SiteCheck) error {
		err := r.Scan(&c.ID, &c.URL, &c.Host, &c.Every, &c.Want, &c.Paused, &c.LastAt, &c.Ms, &c.Fails, &c.DownSince, &c.Error, &c.CertUntil,
			&c.Day.N, &c.Day.Bad, &c.Month.N, &c.Month.Bad)
		c.Down = c.Fails > 1
		return err
	}, `SELECT c.id,c.url,c.host,c.every,c.want,c.paused,c.last_at,c.ms,c.fails,c.down_since,c.error,c.cert_until,
		coalesce(sum(h.n) FILTER (WHERE h.at>?),0),coalesce(sum(h.bad) FILTER (WHERE h.at>?),0),coalesce(sum(h.n),0),coalesce(sum(h.bad),0)
		FROM checks c LEFT JOIN check_hours h ON h.check_id=c.id AND h.at>? WHERE (`+where+`) AND `+inChecks(ctx)+` GROUP BY c.id ORDER BY c.host,c.url`,
		append([]any{t - day, t - day, t - 30*day}, args...)...)
}

func (p *Panel) check(ctx context.Context, id int64) (*SiteCheck, error) {
	l, err := p.checks(ctx, "c.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &l[0], nil
}

func (p *Panel) handleChecks(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.checks(r.Context(), "1=1")
	if err != nil {
		return err
	}
	return reply(w, l)
}

func (p *Panel) handleCheck(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	c, err := p.check(r.Context(), id)
	if err != nil {
		return err
	}
	type spell struct {
		At  int64 `json:"at"`
		N   int64 `json:"n"`
		Bad int64 `json:"bad"`
		Ms  int64 `json:"ms"`
		Max int64 `json:"max"`
	}
	spells := func(step, from int64) ([]spell, error) {
		return rows(r.Context(), p.db, func(r *sql.Rows, v *spell) error { return r.Scan(&v.At, &v.N, &v.Bad, &v.Ms, &v.Max) },
			"SELECT at-at%? AS t,sum(n),sum(bad),coalesce(sum(ms)/nullif(sum(n)-sum(bad),0),0),max(ms_max) FROM check_hours WHERE check_id=? AND at>=? GROUP BY t ORDER BY t", step, id, from)
	}
	t := now()
	hours, err := spells(3600, t-7*day)
	if err != nil {
		return err
	}
	days, err := spells(day, t-t%day-89*day)
	if err != nil {
		return err
	}
	type outage struct {
		Since int64  `json:"since"`
		Until int64  `json:"until"`
		Error string `json:"error"`
	}
	outages, err := rows(r.Context(), p.db, func(r *sql.Rows, v *outage) error { return r.Scan(&v.Since, &v.Until, &v.Error) },
		"SELECT since,until,error FROM outages WHERE check_id=? ORDER BY id DESC LIMIT 50", id)
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"check": c, "hours": hours, "days": days, "outages": outages})
}

type checkInput struct {
	URLs   []string `json:"urls"`
	Every  int64    `json:"every"`
	Want   string   `json:"want"`
	Paused bool     `json:"paused"`
}

func (in *checkInput) valid() error {
	in.Want = strings.TrimSpace(in.Want)
	if !slices.Contains([]int64{60, 300, 900, 3600}, in.Every) {
		return userErr(400, "Pick how often to look: every minute, 5 minutes, 15 minutes or hour.")
	}
	if len(in.Want) > 200 {
		return userErr(400, "Keep the text to look for under 200 characters.")
	}
	return nil
}

func checkURL(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || len(s) > 1000 || u.Scheme != "https" && u.Scheme != "http" || u.User != nil {
		return nil, userErr(400, "Enter an address such as https://example.com, without a user name in it.")
	}
	port := u.Port()
	host := cleanHost(u.Hostname())
	if ip, err := netip.ParseAddr(host); err != nil && !wire.ValidHost(host) || err == nil && ip.Zone() != "" {
		return nil, userErr(400, "Enter an address such as https://example.com.")
	}
	u.Host, u.Fragment = host, ""
	if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	}
	if port != "" {
		u.Host += ":" + port
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}

// handleCheckAdd takes several addresses, so that all domains can be added at
// once. What is looked at already is left alone.
func (p *Panel) handleCheckAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[checkInput](r)
	if err != nil {
		return err
	}
	if err := in.valid(); err != nil {
		return err
	}
	var had int
	if err := p.db.QueryRowContext(r.Context(), "SELECT count(*) FROM checks").Scan(&had); err != nil {
		return err
	}
	if len(in.URLs) == 0 {
		return userErr(400, "Enter an address such as https://example.com.")
	}
	if had+len(in.URLs) > maxChecks {
		return userErr(http.StatusConflict, fmt.Sprintf("The panel looks at %d sites at most.", maxChecks))
	}
	var urls []*url.URL
	for _, a := range in.URLs {
		u, err := checkURL(a)
		if err != nil {
			return err
		}
		if limitOf(r.Context()) != 0 {
			l, err := p.domains(r.Context(), "d.host=?", u.Hostname())
			if err != nil {
				return err
			}
			if len(l) == 0 {
				return userErr(http.StatusForbidden, "You work with some servers and products only, so you can watch the domains on those. "+u.Hostname()+" isn't one of them.")
			}
		}
		urls = append(urls, u)
	}
	added := 0
	for _, u := range urls {
		res, err := p.db.ExecContext(r.Context(), "INSERT INTO checks(url,host,every,want,paused,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING", u.String(), u.Hostname(), in.Every, in.Want, in.Paused, now())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
			p.log(r, s, "check.add", u.String(), "every "+(time.Duration(in.Every)*time.Second).String())
		}
	}
	if added == 0 {
		return userErr(http.StatusConflict, "The panel looks at that already.")
	}
	return reply(w, map[string]int{"added": added})
}

func (p *Panel) handleCheckEdit(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	c, err := p.check(r.Context(), id)
	if err != nil {
		return err
	}
	in, err := decode[checkInput](r)
	if err != nil {
		return err
	}
	if err := in.valid(); err != nil {
		return err
	}
	// It starts afresh, so an outage that was open ends here.
	if _, err := p.db.ExecContext(r.Context(), "UPDATE checks SET every=?,want=?,paused=?,next_at=0,fails=0,down_since=0,error='' WHERE id=?", in.Every, in.Want, in.Paused, id); err != nil {
		return err
	}
	if _, err := p.db.ExecContext(r.Context(), "UPDATE outages SET until=? WHERE check_id=? AND until=0", now(), id); err != nil {
		return err
	}
	p.log(r, s, "check.edit", c.URL, fmt.Sprintf("every %s, paused %t", time.Duration(in.Every)*time.Second, in.Paused))
	return reply(w, nil)
}

func previewCheckRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	c, err := p.check(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	return &Preview{Title: "Stop checking " + c.URL, Type: c.Host, Verb: "Delete check", Goes: []string{"The check of " + c.URL, "Its history of answers and outages"},
		Notes: []string{"The site itself isn't touched. To stop for a while, pause the check instead."}}, nil
}

func runCheckRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	_, err := p.db.ExecContext(ctx, "DELETE FROM checks WHERE id=?", targetID(target))
	return nil, err
}

// --- looking

var errInside = errors.New("the address isn't on the public internet, and the panel only looks at public ones")

// siteClient opens public addresses only. The check is on the address that is
// really dialled, so neither DNS nor a redirect can lead it into the panel's
// own network.
func (p *Panel) siteClient() *http.Client {
	d := &net.Dialer{Timeout: checkTimeout, Resolver: p.resolver(), Control: func(_, addr string, _ syscall.RawConn) error {
		a, err := netip.ParseAddrPort(addr)
		if err != nil {
			return err
		}
		if !public(a.Addr()) && !p.cfg.PrivateIPs {
			return errInside
		}
		return nil
	}}
	return &http.Client{
		Timeout: checkTimeout,
		Transport: &http.Transport{DialContext: d.DialContext, DisableKeepAlives: true, ForceAttemptHTTP2: true, MaxResponseHeaderBytes: 64 << 10,
			TLSHandshakeTimeout: checkTimeout, TLSClientConfig: &tls.Config{RootCAs: p.siteRoots}},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return errors.New("it redirects more than 5 times")
			}
			return nil
		},
	}
}

// look opens a site once. An error is what is wrong with it, for people.
func look(ctx context.Context, cl *http.Client, address, want string) (ms, cert int64, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "ItWorkedOnStaging uptime check")
	start := time.Now()
	res, err := cl.Do(req)
	ms = time.Since(start).Milliseconds()
	if err != nil {
		return ms, 0, plainly(err)
	}
	defer res.Body.Close()
	if res.TLS != nil && len(res.TLS.PeerCertificates) > 0 {
		cert = res.TLS.PeerCertificates[0].NotAfter.Unix()
	}
	if res.StatusCode >= 400 && res.StatusCode != http.StatusUnauthorized { // a password prompt is an answer
		return ms, cert, fmt.Errorf("it answers %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	if want != "" {
		b, err := io.ReadAll(io.LimitReader(res.Body, checkBody))
		if err != nil {
			return ms, cert, plainly(err)
		}
		if !bytes.Contains(b, []byte(want)) {
			return ms, cert, fmt.Errorf("the page doesn't have the text %q", want)
		}
	}
	return ms, cert, nil
}

func plainly(err error) error {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var bad x509.CertificateInvalidError
	var ue *url.Error
	switch {
	case errors.Is(err, errInside):
		return errInside
	case errors.As(err, &dns):
		if dns.IsNotFound {
			return errors.New("the name " + dns.Name + " has no address in DNS")
		}
		return errors.New("DNS doesn't answer for " + dns.Name)
	case errors.As(err, &bad) && bad.Reason == x509.Expired:
		return errors.New("the certificate has run out")
	case errors.As(err, &cert):
		return errors.New("the certificate isn't valid for it")
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ue) && ue.Timeout():
		return fmt.Errorf("no answer within %d seconds", int(checkTimeout.Seconds()))
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("the connection was refused")
	case errors.Is(err, io.EOF), errors.Is(err, syscall.ECONNRESET):
		return errors.New("the connection was closed without an answer")
	case errors.As(err, &ue):
		return ue.Err
	}
	return err
}

// runChecks looks at what is due, a few at a time.
func (p *Panel) runChecks(ctx context.Context) error {
	type due struct {
		id           int64
		url, want    string
		every, fails int64
	}
	l, err := rows(ctx, p.db, func(r *sql.Rows, d *due) error { return r.Scan(&d.id, &d.url, &d.want, &d.every, &d.fails) },
		"SELECT id,url,want,every,fails FROM checks WHERE paused=0 AND next_at<=? ORDER BY next_at LIMIT 100", now())
	if err != nil || len(l) == 0 {
		return err
	}
	cl := p.siteClient()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, d := range l {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			at := now()
			ms, cert, bad := look(ctx, cl, d.url, d.want)
			if ctx.Err() != nil {
				return
			}
			if err := p.saveLook(ctx, d.id, at, d.every, ms, cert, bad); err != nil {
				p.Log.Error("uptime check", "err", err)
			}
		})
	}
	wg.Wait()
	return nil
}

// saveLook writes down one look. A site counts as down when the second look
// in a row fails, from the time of the first.
func (p *Panel) saveLook(ctx context.Context, id, at, every, ms, cert int64, bad error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fails, since, wrong int64
	var had string
	// It may have been deleted or paused while the site took its time.
	if err := tx.QueryRowContext(ctx, "SELECT fails,down_since,error FROM checks WHERE id=? AND paused=0", id).Scan(&fails, &since, &had); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	next, text := at+every, ""
	was := fails > 1
	if bad != nil {
		text = sentence(bad)
		wrong = 1
		if fails++; fails == 1 {
			since, next = at, at+min(every, checkAgain)
		}
	} else {
		fails, since = 0, 0
	}
	q := func(sql string, args ...any) {
		if err == nil {
			_, err = tx.ExecContext(ctx, sql, args...)
		}
	}
	q("UPDATE checks SET next_at=?,last_at=?,ms=?,fails=?,down_since=?,error=?,cert_until=CASE WHEN ?>0 THEN ? ELSE cert_until END WHERE id=?", next, at, ms, fails, since, text, cert, cert, id)
	good := ms * (1 - wrong)
	q("INSERT INTO check_hours(check_id,at,n,bad,ms,ms_max) VALUES(?,?,1,?,?,?) ON CONFLICT DO UPDATE SET n=n+1,bad=bad+excluded.bad,ms=ms+excluded.ms,ms_max=max(ms_max,excluded.ms_max)", id, at-at%3600, wrong, good, good)
	switch {
	case fails == 2:
		q("INSERT INTO outages(check_id,since,error) VALUES(?,?,?)", id, since, text)
	case was && fails == 0:
		q("UPDATE outages SET until=? WHERE check_id=? AND until=0", at, id)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if was != (fails > 1) || had != text {
		p.bus.publish("check", map[string]int64{"id": id})
	}
	return nil
}

func (p *Panel) cleanChecks(ctx context.Context) error {
	_, err := p.db.ExecContext(ctx, "DELETE FROM check_hours WHERE at<?", now()-100*day)
	_, err2 := p.db.ExecContext(ctx, "DELETE FROM outages WHERE until>0 AND until<?", now()-365*day)
	return errors.Join(err, err2)
}

// checkAlerts also warns of certificates that nobody renews.
func (p *Panel) checkAlerts(ctx context.Context) (out []Alert, err error) {
	l, err := p.checks(ctx, "c.paused=0 AND (c.fails>1 OR c.cert_until>0 AND c.cert_until<?)", now()+7*day)
	for _, c := range l {
		link := fmt.Sprintf("/uptime/%d", c.ID)
		if c.Down {
			out = append(out, Alert{"error", c.Host + " is down", c.URL + " since " + when(c.DownSince) + ": " + c.Error, link})
		} else if c.CertUntil < now()+7*day && c.CertUntil > 0 {
			out = append(out, Alert{"error", "The certificate of " + c.Host + " runs out", "It ends " + when(c.CertUntil) + " and hasn't been renewed.", link})
		}
	}
	return out, err
}
