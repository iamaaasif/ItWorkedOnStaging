package panel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Certificates are ordered by the panel, not by the servers: it proves control
// of a name with a DNS record, so a site has its certificate before any visitor
// is sent to it, and no server ever holds the Cloudflare token.

func pemKey(k *ecdsa.PrivateKey) string {
	b, _ := x509.MarshalECPrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b}))
}

func (p *Panel) acmeClient(ctx context.Context) (*acme.Client, error) {
	text, err := p.secret(ctx, "acme_key")
	if err != nil {
		return nil, err
	}
	c := &acme.Client{DirectoryURL: p.cfg.ACMEDir, UserAgent: "iwos-panel"}
	if b, _ := pem.Decode([]byte(text)); b != nil {
		c.Key, err = x509.ParseECPrivateKey(b.Bytes)
		return c, err
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	c.Key = k
	if _, err := c.Register(ctx, &acme.Account{}, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("Let's Encrypt didn't accept an account: %w", err)
	}
	return c, p.setSecret(ctx, "acme_key", pemKey(k))
}

type certificate struct {
	Cert, Key string
	Until     int64
}

// due says when to renew: with a third of its life left, whatever that life is,
// because Let's Encrypt is making it shorter in steps.
func due(issued, until int64) bool { return now() > until-(until-issued)/3 }

func (p *Panel) savedCert(ctx context.Context, host string) (c certificate, renew bool, err error) {
	var box []byte
	var issued int64
	err = p.db.QueryRowContext(ctx, "SELECT cert,key,issued_at,until FROM certs WHERE host=? AND cert<>''", host).Scan(&c.Cert, &box, &issued, &c.Until)
	if errors.Is(err, sql.ErrNoRows) {
		return c, true, nil
	}
	if err == nil {
		c.Key, err = p.vault.open(box, "cert:"+host)
	}
	return c, due(issued, c.Until), err
}

// certificate returns a good certificate for a name, ordering one if needed.
func (p *Panel) certificate(ctx context.Context, host string, line func(string)) (certificate, error) {
	old, renew, err := p.savedCert(ctx, host)
	if err != nil || !renew {
		return old, err
	}
	fresh, err := p.orderCert(ctx, host, line)
	if err != nil {
		if ctx.Err() == nil {
			// Wait longer after each failure; Let's Encrypt limits those.
			_, _ = p.db.Exec(`INSERT INTO certs(host,cert,key,issued_at,until,tries,next_try,error) VALUES(?,'',x'',0,0,1,?,?)
				ON CONFLICT DO UPDATE SET tries=tries+1, next_try=?+min(86400, 900*(1<<min(tries,7))), error=excluded.error`, host, now()+900, err.Error(), now())
		}
		if old.Cert != "" && old.Until > now()+3600 {
			line("Warning: renewing failed, so the current certificate stays: " + err.Error())
			return old, nil
		}
		return old, err
	}
	_, err = p.db.ExecContext(ctx, `INSERT INTO certs(host,cert,key,issued_at,until) VALUES(?,?,?,?,?)
		ON CONFLICT DO UPDATE SET cert=excluded.cert,key=excluded.key,issued_at=excluded.issued_at,until=excluded.until,tries=0,next_try=0,error=''`,
		host, fresh.Cert, p.vault.seal(fresh.Key, "cert:"+host), now(), fresh.Until)
	return fresh, err
}

func (p *Panel) orderCert(ctx context.Context, host string, line func(string)) (certificate, error) {
	var out certificate
	cf, err := p.cf(ctx)
	if err != nil {
		return out, err
	}
	zone, err := cf.zoneOf(ctx, strings.TrimPrefix(host, "*."))
	if err != nil {
		return out, err
	}
	if zone == nil {
		return out, userErr(http.StatusConflict, host+" isn't in the connected Cloudflare account, and the panel gets certificates through Cloudflare DNS.")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c, err := p.acmeClient(ctx)
	if err != nil {
		return out, err
	}
	order, err := c.AuthorizeOrder(ctx, acme.DomainIDs(host))
	if err != nil {
		return out, err
	}
	for _, u := range order.AuthzURLs {
		az, err := c.GetAuthorization(ctx, u)
		if err != nil {
			return out, err
		}
		if az.Status == acme.StatusValid {
			continue
		}
		i := slices.IndexFunc(az.Challenges, func(x *acme.Challenge) bool { return x.Type == "dns-01" })
		if i < 0 {
			return out, errors.New("Let's Encrypt offered no DNS check")
		}
		val, err := c.DNS01ChallengeRecord(az.Challenges[i].Token)
		if err != nil {
			return out, err
		}
		name := "_acme-challenge." + az.Identifier.Value
		id, err := cf.put(ctx, zone.ID, Record{Type: "TXT", Name: name, Content: `"` + val + `"`, TTL: 60})
		if err != nil {
			return out, err
		}
		defer func() {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			defer cancel()
			_ = cf.remove(c, zone.ID, id)
		}()
		line("Waiting for the check record to show up in DNS")
		p.waitTXT(ctx, zone, name, val)
		if _, err := c.Accept(ctx, az.Challenges[i]); err != nil {
			return out, err
		}
		if _, err := c.WaitAuthorization(ctx, az.URI); err != nil {
			var ae *acme.AuthorizationError
			if errors.As(err, &ae) && len(ae.Errors) > 0 {
				err = ae.Errors[0]
			}
			return out, fmt.Errorf("Let's Encrypt couldn't check the domain: %w", err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return out, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{}, DNSNames: []string{host}}, key)
	if err != nil {
		return out, err
	}
	if order, err = c.WaitOrder(ctx, order.URI); err != nil {
		return out, err
	}
	der, _, err := c.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		// The library gets lost when the answer doesn't repeat the order's
		// address, which it doesn't have to. Look at the order itself.
		o, e := c.WaitOrder(ctx, order.URI)
		if e != nil || o.CertURL == "" {
			return out, err
		}
		if der, err = c.FetchCert(ctx, o.CertURL, true); err != nil {
			return out, err
		}
	}
	leaf, err := x509.ParseCertificate(der[0])
	if err != nil {
		return out, err
	}
	var chain strings.Builder
	for _, d := range der {
		_ = pem.Encode(&chain, &pem.Block{Type: "CERTIFICATE", Bytes: d})
	}
	line("Certificate issued, valid until " + leaf.NotAfter.Format("2 Jan 2006"))
	return certificate{chain.String(), pemKey(key), leaf.NotAfter.Unix()}, nil
}

// resolver looks names up, at one fixed server if the config says so.
func (p *Panel) resolver() *net.Resolver {
	if p.cfg.DNS == "" {
		return net.DefaultResolver
	}
	return resolverAt(p.cfg.DNS)
}

func resolverAt(addr string) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
	}}
}

// waitTXT asks the zone's own name servers, whose answers aren't cached. After a
// minute it goes on anyway: the check itself has the last word.
func (p *Panel) waitTXT(ctx context.Context, z *Zone, name, val string) {
	rs := []*net.Resolver{p.resolver()}
	if p.cfg.DNS == "" {
		rs = nil
		for _, ns := range z.NameServers {
			rs = append(rs, resolverAt(net.JoinHostPort(ns, "53")))
		}
	}
	for end := time.Now().Add(time.Minute); time.Now().Before(end) && ctx.Err() == nil; {
		seen := len(rs) > 0
		for _, r := range rs {
			c, cancel := context.WithTimeout(ctx, 4*time.Second)
			l, _ := r.LookupTXT(c, name+".")
			cancel()
			seen = seen && slices.Contains(l, val)
		}
		if seen {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// renewCerts runs in the background and renews what is due.
func (p *Panel) renewCerts(ctx context.Context) error {
	hosts, err := rows(ctx, p.db, func(r *sql.Rows, h *string) error { return r.Scan(h) },
		"SELECT host FROM certs WHERE ?>until-(until-issued_at)/3 AND next_try<=?", now(), now())
	if err != nil {
		return err
	}
	for _, h := range hosts {
		var domain int64
		var server string
		_ = p.db.QueryRowContext(ctx, "SELECT id FROM domains WHERE host=?", h).Scan(&domain)
		_ = p.db.QueryRowContext(ctx, "SELECT server_id FROM mail_servers WHERE host=?", h).Scan(&server)
		if domain == 0 && server == "" { // nothing uses it any more
			if _, err := p.db.ExecContext(ctx, "DELETE FROM certs WHERE host=?", h); err != nil {
				return err
			}
			continue
		}
		job, err := p.start(Job{Kind: "certificate", Title: "Renew the certificate of " + h, ServerID: server, By: "Panel"}, func(ctx context.Context, out func(wire.Progress)) error {
			if domain != 0 {
				if err := p.setupDomain(ctx, domain, out); err != nil {
					return err
				}
			}
			if server != "" {
				return p.applyMail(ctx, server, "", out)
			}
			return nil
		})
		if err != nil {
			return err
		}
		p.wait(ctx, job.ID)
	}
	return nil
}
