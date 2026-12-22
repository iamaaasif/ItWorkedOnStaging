package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// This file asks a server's own CyberPanel to make changes, through the API it
// has for outside panels (POST /cloudAPI/). CyberPanel stays the only one that
// edits its files. Nothing here writes to them.
//
// The connection is a permission the owner gives per server. It lives in
// cyberpanel.json on that server and works on a watch-only server too.

type cyberConn struct {
	Auth  string `json:"auth"`
	Since int64  `json:"since"`
}

const cyberFile = "cyberpanel.json"

var (
	errCyberAuth = errors.New("CyberPanel didn't accept that. Check that API access is on for admin, that the token is current, and that admin has no two-factor sign-in, because CyberPanel's API then wants a fresh code with every request")
	errCyberOff  = errors.New("CyberPanel isn't connected on this server; connect it on the server's CyberPanel page first")

	reCyToken = regexp.MustCompile(`^(cp_api_v1_[A-Za-z0-9_-]{64}|[0-9a-f]{64})$`)
	reStatus  = regexp.MustCompile(`^/home/cyberpanel/[0-9]{1,10}$`)
	reLSPHP   = regexp.MustCompile(`^lsphp([5-9])([0-9])$`)
	reSSLNote = regexp.MustCompile(`\s*\[(200|404)\]\s*`)
)

func (a *Agent) cyberPath(p string) string { return filepath.Join("/", a.Root, p) }

func (a *Agent) cyberConn() *cyberConn {
	var c cyberConn
	b, err := os.ReadFile(a.file(cyberFile))
	if err != nil || json.Unmarshal(b, &c) != nil || c.Auth == "" {
		return nil
	}
	return &c
}

func (a *Agent) cyberStatus() *wire.CyberStatus {
	st := &wire.CyberStatus{}
	if _, err := os.Stat(a.cyberPath("/usr/local/CyberCP")); err != nil {
		return st
	}
	st.Found = true
	var v struct {
		Version string
		Build   json.Number
	}
	if json.Unmarshal([]byte(readFile(a.cyberPath("/usr/local/CyberCP/version.txt"))), &v) == nil && v.Version != "" {
		st.Version = v.Version
		if v.Build != "" {
			st.Version += "." + v.Build.String()
		}
	}
	if c := a.cyberConn(); c != nil {
		st.Connected, st.Since = true, c.Since
	}
	return st
}

// cyberConnect checks the token against CyberPanel before keeping it.
func (a *Agent) cyberConnect(ctx context.Context, token string) error {
	if !a.cyberStatus().Found {
		return errors.New("CyberPanel isn't installed on this server")
	}
	if len(token) > 200 || strings.ContainsAny(token, "\r\n") || strings.TrimSpace(token) == "" {
		return errors.New("paste the API token of CyberPanel's admin")
	}
	t := strings.TrimSpace(token)
	for _, p := range []string{"Basic ", "Bearer "} {
		t = strings.TrimSpace(strings.TrimPrefix(t, p))
	}
	if !reCyToken.MatchString(t) { // 2.x makes the token out of the password and doesn't show it
		t = fmt.Sprintf("%x", sha256.Sum256([]byte("admin:"+token)))
	}
	c := cyberConn{Auth: "Basic " + t, Since: time.Now().Unix()}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := a.cyberAsk(ctx, &c, "verifyLogin", nil); err != nil {
		return err
	}
	b, _ := json.Marshal(c)
	return writeAtomic(a.file(cyberFile), b, 0o600, 0, 0)
}

func (a *Agent) cyberDisconnect() error {
	if err := os.Remove(a.file(cyberFile)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// cyberClient trusts exactly the certificate that CyberPanel has on disk. It
// is usually self-signed, so there is no authority to check it with.
func (a *Agent) cyberClient() (*http.Client, string, error) {
	block, _ := pem.Decode([]byte(readFile(a.cyberPath("/usr/local/lscp/conf/cert.pem"))))
	if block == nil {
		return nil, "", errors.New("CyberPanel's certificate can't be read, so the agent can't be sure it talks to CyberPanel")
	}
	port := 8090
	bind := strings.TrimSpace(readFile(a.cyberPath("/usr/local/lscp/conf/bind.conf")))
	if n, err := strconv.Atoi(bind[strings.LastIndex(bind, ":")+1:]); err == nil && n > 0 && n < 65536 {
		port = n
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, // replaced by the comparison below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, block.Bytes) {
				return errors.New("what answers on CyberPanel's port shows another certificate than CyberPanel's own. If that was just renewed, restart it with: systemctl restart lscpd")
			}
			return nil
		}}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: tc, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		"https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/cloudAPI/", nil
}

type cyberReply map[string]any

func (r cyberReply) str(k string) string { s, _ := r[k].(string); return s }
func (r cyberReply) num(k string) int {
	switch v := r[k].(type) {
	case float64:
		return int(v)
	case bool:
		if v {
			return 1
		}
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

// list reads a list, which CyberPanel sends as JSON inside a string.
func (r cyberReply) list(k string, out any) error {
	switch v := r[k].(type) {
	case string:
		return json.Unmarshal([]byte(v), out)
	case nil:
		return nil
	default:
		b, _ := json.Marshal(v)
		return json.Unmarshal(b, out)
	}
}

// cyberError is CyberPanel saying no, in its own words.
type cyberError string

func (e cyberError) Error() string { return "CyberPanel says: " + string(e) }

func (a *Agent) cyberAsk(ctx context.Context, c *cyberConn, controller string, in map[string]any) (cyberReply, error) {
	if c == nil {
		if c = a.cyberConn(); c == nil {
			return nil, errCyberOff
		}
	}
	hc, url, err := a.cyberClient()
	if err != nil {
		return nil, err
	}
	body := map[string]any{"controller": controller, "serverUserName": "admin"}
	for k, v := range in {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", c.Auth)
	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("CyberPanel doesn't answer: %w", errors.Unwrap(err))
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var out cyberReply
	if json.Unmarshal(raw, &out) != nil {
		return nil, fmt.Errorf("CyberPanel gave an answer the agent doesn't understand (HTTP %d); it may be a version whose API is different", res.StatusCode)
	}
	if out.num("status") == 1 {
		return out, nil
	}
	msg := first(out.str("error_message"), out.str("errorMessage"))
	switch msg {
	case "Invalid login information.", "Could not authorize access to API.", "API Access Disabled.", "'HTTP_AUTHORIZATION'":
		return out, errCyberAuth
	case "", "None":
		msg = "it didn't work, without a reason. Its log is /home/cyberpanel/error-logs.txt"
	}
	if len(msg) > 600 {
		msg = msg[:600]
	}
	return out, cyberError(reSSLNote.ReplaceAllString(msg, ""))
}

// --- reading

func (a *Agent) cyberCert(host string) (c wire.CyberCert) {
	if !wire.ValidHost(host) {
		return
	}
	block, _ := pem.Decode([]byte(readFile(a.cyberPath("/etc/letsencrypt/live/" + host + "/fullchain.pem"))))
	if block == nil {
		return
	}
	x, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return
	}
	return wire.CyberCert{Until: x.NotAfter.Unix(), Public: !bytes.Equal(x.RawIssuer, x.RawSubject)}
}

const (
	cyberMaxPages = 100 // of ten sites
	cyberPoll     = 2 * time.Second
)

func (a *Agent) cyberSites(ctx context.Context) (*wire.CyberSites, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out := &wire.CyberSites{Sites: []wire.CyberSite{}, Packages: []string{}, PHP: a.cyberPHP()}
	seen := map[string]bool{}
	for page := 1; page <= cyberMaxPages; page++ {
		r, err := a.cyberAsk(ctx, nil, "fetchWebsites", map[string]any{"page": page})
		if err != nil {
			return nil, err
		}
		if r.num("listWebSiteStatus") != 1 {
			return nil, cyberError(first(r.str("error_message"), "the list of websites can't be read"))
		}
		var l []struct{ Domain, Admin, Package, State, DiskUsed string }
		if err := r.list("data", &l); err != nil {
			return nil, err
		}
		fresh := 0
		for _, x := range l {
			if seen[x.Domain] {
				continue
			}
			seen[x.Domain], fresh = true, fresh+1
			out.Sites = append(out.Sites, wire.CyberSite{Domain: x.Domain, Package: x.Package, Owner: x.Admin, State: x.State, Disk: x.DiskUsed, Cert: a.cyberCert(x.Domain)})
		}
		if len(l) < 10 || fresh == 0 {
			break
		}
	}
	for i := range out.Sites {
		s := &out.Sites[i]
		r, err := a.cyberAsk(ctx, nil, "fetchDomains", map[string]any{"masterDomain": s.Domain})
		if err != nil {
			return nil, err
		}
		var l []struct{ ChildDomain string }
		if err := r.list("data", &l); err != nil {
			return nil, err
		}
		s.Children = []wire.CyberSite{}
		for _, x := range l {
			s.Children = append(s.Children, wire.CyberSite{Domain: x.ChildDomain, Cert: a.cyberCert(x.ChildDomain)})
		}
	}
	r, err := a.cyberAsk(ctx, nil, "fetchPackages", nil)
	if err != nil {
		return nil, err
	}
	var l []struct{ PackageName string }
	if err := r.list("data", &l); err != nil {
		return nil, err
	}
	for _, x := range l {
		out.Packages = append(out.Packages, x.PackageName)
	}
	return out, nil
}

func (a *Agent) cyberPHP() []string {
	l := []string{}
	ds, _ := os.ReadDir(a.cyberPath("/usr/local/lsws"))
	for _, d := range ds {
		if m := reLSPHP.FindStringSubmatch(d.Name()); m != nil {
			if _, err := os.Stat(filepath.Join(a.cyberPath("/usr/local/lsws"), d.Name(), "bin/lsphp")); err == nil {
				l = append(l, m[1]+"."+m[2])
			}
		}
	}
	slices.Sort(l)
	slices.Reverse(l)
	return l
}

func (a *Agent) cyberBoxes(ctx context.Context, d wire.CyberDomain) ([]wire.CyberBox, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	out := []wire.CyberBox{}
	r, err := a.cyberAsk(ctx, nil, "getEmailsForDomain", map[string]any{"domain": d.Domain})
	if ce := cyberError(""); errors.As(err, &ce) && strings.HasPrefix(string(ce), "No email accounts") {
		return out, nil // how it says that the list is empty
	}
	if err != nil {
		return nil, err
	}
	var l []struct{ Email, DiskUsage string }
	if err := r.list("data", &l); err != nil {
		return nil, err
	}
	for _, x := range l {
		out = append(out, wire.CyberBox{Address: x.Email, Disk: x.DiskUsage})
	}
	return out, nil
}

// --- changing

func (a *Agent) cyberSiteAdd(ctx context.Context, s wire.CyberSiteAdd, emit func(any) error) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if !slices.Contains(a.cyberPHP(), s.PHP) {
		return errors.New("CyberPanel on this server has no PHP " + s.PHP)
	}
	const step = "CyberPanel sets up the site"
	line := func(l string) { _ = emit(wire.Progress{Step: step, Line: l}) }
	ctrl, in := "submitWebsiteCreation", map[string]any{"domainName": s.Domain, "adminEmail": s.Email, "phpSelection": "PHP " + s.PHP, "package": s.Package,
		"websiteOwner": "admin", "ssl": 1, "dkimCheck": 1, "openBasedir": 1, "apacheBackend": 0, "mailDomain": 1}
	if s.Parent != "" {
		ctrl, in = "submitDomainCreation", map[string]any{"masterDomain": s.Parent, "domainName": s.Domain, "phpSelection": "PHP " + s.PHP,
			"path": "", "ssl": 1, "dkimCheck": 1, "openBasedir": 1, "apacheBackend": 0}
	}
	line("Asking for " + s.Domain)
	r, err := a.cyberAsk(ctx, nil, ctrl, in)
	if err != nil {
		return err
	}
	file := r.str("tempStatusPath")
	if !reStatus.MatchString(file) {
		return errors.New("CyberPanel started but didn't say where to follow it; look in CyberPanel whether the site is there")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	for last, miss := "", 0; ; {
		select {
		case <-ctx.Done():
			return errors.New("CyberPanel is still working on it; look in CyberPanel how it ended")
		case <-time.After(cyberPoll):
		}
		r, err := a.cyberAsk(ctx, nil, "statusFunc", map[string]any{"statusFile": file})
		if err != nil {
			if r.num("abort") == 1 {
				return err
			}
			// The file shows up a moment after the start.
			if miss++; miss > 15 {
				return fmt.Errorf("lost track of the setup; look in CyberPanel whether the site is there: %w", err)
			}
			continue
		}
		miss = 0
		if now := strings.TrimSpace(reSSLNote.ReplaceAllString(r.str("currentStatus"), "")); now != "" && now != last {
			line(now)
			last = now
		}
		if r.num("abort") == 1 {
			break
		}
	}
	switch c := a.cyberCert(s.Domain); {
	case c.Until == 0:
		line("There is no certificate yet. Issue one when the domain points to this server.")
	case !c.Public:
		line("It has a certificate that browsers don't trust. Issue one when the domain points to this server.")
	default:
		line("Its certificate works until " + time.Unix(c.Until, 0).UTC().Format("2 Jan 2006"))
	}
	return nil
}

func (a *Agent) cyberSSL(ctx context.Context, d wire.CyberDomain) (*wire.CyberCert, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if _, err := a.cyberAsk(ctx, nil, "issueSSL", map[string]any{"virtualHost": d.Domain}); err != nil {
		return nil, err
	}
	// Some versions answer yes after falling back to a self-signed one.
	c := a.cyberCert(d.Domain)
	if !c.Public {
		return nil, errors.New("CyberPanel says it's done, but the certificate isn't one that browsers trust. Check that " + d.Domain + " points to this server, then try again")
	}
	return &c, nil
}

func (a *Agent) cyberBoxSave(ctx context.Context, b wire.CyberBox) error {
	if err := b.Validate(); err != nil {
		return err
	}
	if b.Password == "" {
		return errors.New("enter a password")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if !b.New {
		_, err := a.cyberAsk(ctx, nil, "submitPasswordChange", map[string]any{"email": b.Address, "passwordByPass": b.Password})
		return err
	}
	name, domain, _ := strings.Cut(b.Address, "@")
	_, err := a.cyberAsk(ctx, nil, "submitEmailCreation", map[string]any{"domain": domain, "username": name, "passwordByPass": b.Password})
	return err
}

func (a *Agent) cyberBoxDelete(ctx context.Context, address string) error {
	if err := (wire.CyberBox{Address: address}).Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := a.cyberAsk(ctx, nil, "submitEmailDeletion", map[string]any{"email": address})
	return err
}

func (a *Agent) cyberSiteDelete(ctx context.Context, d wire.CyberDomain) error {
	if err := d.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	ctrl, in := "submitWebsiteDeletion", map[string]any{"websiteName": d.Domain}
	if d.Child {
		ctrl, in["DeleteDocRoot"] = "submitDomainDeletion", 0
	}
	r, err := a.cyberAsk(ctx, nil, ctrl, in)
	if err != nil {
		return err
	}
	if r.num("websiteDeleteStatus") != 1 && r.str("state") != "pending" {
		return cyberError(first(r.str("error_message"), "the deletion isn't finished; look in CyberPanel"))
	}
	// 2.x answers before it is done, and says yes whatever happens then.
	for wait := time.After(5 * time.Minute); ; {
		l, err := a.cyberSites(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(l.Sites, func(s wire.CyberSite) bool {
			return s.Domain == d.Domain || slices.ContainsFunc(s.Children, func(c wire.CyberSite) bool { return c.Domain == d.Domain })
		}) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
			return errors.New("CyberPanel was asked, but still lists " + d.Domain + "; look in CyberPanel how it ended")
		case <-time.After(cyberPoll):
		}
	}
}
