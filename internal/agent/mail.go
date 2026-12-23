package agent

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// A mail server is Postfix (sending and receiving), Dovecot (mailboxes and
// logins) and Rspamd (spam checks and DKIM signing). The panel sends the whole
// setup each time and the files below are written from it.

const (
	mailMark    = "# Managed by iwos-agent"
	postfixConf = "/etc/postfix/main.cf"
	dovecotConf = "/etc/dovecot/iwos.conf"
	mailRoot    = "/var/vmail"
	mailTrash   = mailRoot + "/.trash"
	dkimDir     = "/var/lib/rspamd/dkim"
	mailTLS     = "/etc/iwos-mail"
)

func (a *Agent) applyMail(ctx context.Context, m wire.MailSetup, emit func(any) error) (*wire.MailApplied, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	unlock, err := a.lock("/system")
	if err != nil {
		return nil, errors.New("another change to this server is still running")
	}
	defer unlock()
	if err := mailFree(ctx); err != nil {
		return nil, err
	}
	out := &wire.MailApplied{DKIM: map[string]string{}}
	if m.Relay.Host == "" && m.Server == nil {
		for _, s := range []string{"postfix", "dovecot", "rspamd"} {
			if exists("/usr/lib/systemd/system/" + s + ".service") {
				_, _ = run(ctx, "systemctl", "disable", "--now", s)
			}
		}
		// The mailboxes themselves stay where they are.
		os.Remove(dovecotConf)
		a.refreshGuard(ctx)
		return out, a.openMail(ctx)
	}
	a.roomyMemory(ctx, emit)
	if err := timed(emit, "Packages", func(line func(string)) error { return mailPackages(ctx, m.Server != nil, line) }); err != nil {
		return nil, err
	}
	if m.Server != nil {
		if err := timed(emit, "Mailboxes", func(line func(string)) error { return a.applyBoxes(ctx, m.Server, line) }); err != nil {
			return nil, err
		}
		if err := timed(emit, "Spam filter and signing", func(line func(string)) error {
			for _, d := range m.Server.Domains {
				if out.DKIM[d], err = dkimKey(d); err != nil {
					return err
				}
			}
			return applyRspamd(ctx)
		}); err != nil {
			return nil, err
		}
	}
	if err := timed(emit, "Postfix", func(line func(string)) error { return applyPostfix(ctx, m, line) }); err != nil {
		return nil, err
	}
	if m.Server != nil {
		if err := timed(emit, "Ports", func(line func(string)) error {
			if err := a.openMail(ctx); err != nil {
				return err
			}
			a.refreshGuard(ctx)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if m.Relay.Test != "" {
		return out, timed(emit, "Test mail", func(line func(string)) error { return testMail(ctx, m, line) })
	}
	return out, nil
}

// mailFree refuses to take over a mail server that something else set up, such
// as a hosting panel. Its mail must not be at risk from a click here.
func mailFree(ctx context.Context) error {
	if exists(postfixConf) && !strings.HasPrefix(readFile(postfixConf), mailMark) {
		return errors.New("this server already has a mail setup that wasn't made by the panel, so it is left alone")
	}
	if !exists(postfixConf) || !active(ctx, "postfix") {
		if c, err := net.DialTimeout("tcp", "127.0.0.1:25", time.Second); err == nil {
			c.Close()
			return errors.New("another mail program already answers on this server, so it is left alone")
		}
	}
	if exists("/etc/dovecot/dovecot.conf") && !exists(dovecotConf) && active(ctx, "dovecot") {
		return errors.New("this server already has a Dovecot that wasn't set up by the panel, so it is left alone")
	}
	return nil
}

// openMail brings the firewall in line, if it is on.
func (a *Agent) openMail(ctx context.Context) error {
	s, err := a.security(ctx)
	if err != nil || !s.Firewall {
		return err
	}
	return applyFirewall(ctx, *s, sshPorts(sshd(ctx)), func(string) {})
}

func mailPackages(ctx context.Context, server bool, line func(string)) error {
	pkgs := []string{}
	if !exists("/usr/sbin/postfix") {
		pkgs = append(pkgs, "postfix", "libsasl2-modules", "ca-certificates")
	}
	if server {
		for bin, p := range map[string]string{"/usr/sbin/dovecot": "dovecot-core", "/usr/lib/dovecot/imap": "dovecot-imapd", "/usr/lib/dovecot/lmtp": "dovecot-lmtpd", "/usr/bin/sievec": "dovecot-sieve", "/usr/bin/rspamd": "rspamd"} {
			if !exists(bin) {
				pkgs = append(pkgs, p)
			}
		}
	}
	if len(pkgs) == 0 {
		return nil
	}
	slices.Sort(pkgs)
	if err := apt(ctx, line, "update"); err != nil {
		return err
	}
	// Without this Postfix would come up with a guess of its own.
	if err := pipe(ctx, strings.NewReader("postfix postfix/main_mailer_type select No configuration\n"), io.Discard, nil, "debconf-set-selections"); err != nil {
		return err
	}
	// The packages start Dovecot with their sample config, which fails to install
	// at all on servers without IPv6.
	if server && !exists("/usr/sbin/dovecot") && !exists("/proc/net/if_inet6") {
		if err := os.MkdirAll("/etc/dovecot", 0o755); err != nil {
			return err
		}
		if err := writeAtomic("/etc/dovecot/local.conf", []byte("listen = *\n"), 0o644, 0, 0); err != nil {
			return err
		}
	}
	return aptInstall(ctx, line, pkgs...)
}

func vmail(ctx context.Context) (uid, gid int, err error) {
	u, err := user.Lookup("vmail")
	if err != nil {
		if _, err = run(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", mailRoot, "--shell", "/usr/sbin/nologin", "vmail"); err != nil {
			return
		}
		if u, err = user.Lookup("vmail"); err != nil {
			return
		}
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(u.Gid)
	return
}

func boxDir(address string) string {
	l, d, _ := strings.Cut(address, "@")
	return filepath.Join(mailRoot, d, l)
}

func (a *Agent) applyBoxes(ctx context.Context, m *wire.MailServer, line func(string)) error {
	uid, gid, err := vmail(ctx)
	if err != nil {
		return err
	}
	for _, d := range []string{mailRoot, mailTrash, mailTLS} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	if err := errors.Join(os.Chown(mailRoot, uid, gid), os.Chown(mailTrash, 0, 0), os.Chmod(mailTrash, 0o700)); err != nil {
		return err
	}
	if err := errors.Join(writeAtomic(mailTLS+"/cert.pem", []byte(m.Cert), 0o644, 0, 0), writeAtomic(mailTLS+"/key.pem", []byte(m.Key), 0o600, 0, 0)); err != nil {
		return err
	}
	var users strings.Builder
	want := map[string]bool{}
	for _, b := range m.Boxes {
		hash := "{CRYPT}*" // matches no password
		if b.Hash != "" {
			hash = "{BLF-CRYPT}" + b.Hash
		}
		extra := ""
		if b.QuotaMB > 0 {
			extra = fmt.Sprintf("userdb_quota_rule=*:storage=%dM", b.QuotaMB)
		}
		fmt.Fprintf(&users, "%s:%s::::::%s\n", b.Address, hash, extra)
		want[b.Address] = true
		if dir := boxDir(b.Address); !exists(dir) {
			if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
				return err
			}
			if err := os.Chown(filepath.Dir(dir), uid, gid); err != nil {
				return err
			}
			if old := trashedBox(b.Address); old != "" {
				if err := os.Rename(old, dir); err != nil {
					return err
				}
				line("Brought back the mail of " + b.Address)
			}
		}
	}
	for _, have := range boxesOnDisk() {
		if !want[have] {
			if err := trashBox(have); err != nil {
				return err
			}
			line(fmt.Sprintf("Put the mail of %s in the trash for %d days", have, wire.TrashDays))
		}
	}
	gd, err := user.LookupGroup("dovecot")
	if err != nil {
		return err
	}
	dgid, _ := strconv.Atoi(gd.Gid)
	if err := writeAtomic("/etc/dovecot/iwos-users", []byte(users.String()), 0o640, 0, dgid); err != nil {
		return err
	}
	if err := os.MkdirAll("/etc/dovecot/iwos-sieve", 0o755); err != nil {
		return err
	}
	const sieve = "/etc/dovecot/iwos-sieve/spam.sieve"
	if err := writeAtomic(sieve, []byte("require [\"fileinto\", \"mailbox\"];\nif header :is \"X-Spam\" \"Yes\" { fileinto :create \"Junk\"; stop; }\n"), 0o644, 0, 0); err != nil {
		return err
	}
	listen := "*"
	if exists("/proc/net/if_inet6") {
		listen = "*, ::"
	}
	conf := fmt.Sprintf(`# Managed by iwos-agent. Changes here are overwritten.
protocols = imap lmtp
listen = %[5]s
auth_mechanisms = plain login
auth_username_format = %%Lu
disable_plaintext_auth = yes
ssl = required
ssl_min_protocol = TLSv1.2
ssl_cert = <%[1]s/cert.pem
ssl_key = <%[1]s/key.pem
mail_location = maildir:%[2]s/%%d/%%n/Maildir
mail_uid = vmail
mail_gid = vmail
first_valid_uid = 1
mail_plugins = quota
passdb {
  driver = passwd-file
  args = scheme=BLF-CRYPT username_format=%%u /etc/dovecot/iwos-users
}
userdb {
  driver = passwd-file
  args = username_format=%%u /etc/dovecot/iwos-users
  default_fields = uid=vmail gid=vmail home=%[2]s/%%d/%%n
}
namespace inbox {
  inbox = yes
  mailbox Drafts {
    auto = subscribe
    special_use = \Drafts
  }
  mailbox Junk {
    auto = subscribe
    special_use = \Junk
  }
  mailbox Sent {
    auto = subscribe
    special_use = \Sent
  }
  mailbox Trash {
    auto = subscribe
    special_use = \Trash
  }
}
service imap-login {
  inet_listener imap {
    port = 0
  }
  inet_listener imaps {
    port = 993
    ssl = yes
  }
}
service lmtp {
  unix_listener /var/spool/postfix/private/dovecot-lmtp {
    mode = 0600
    user = postfix
    group = postfix
  }
}
service auth {
  unix_listener /var/spool/postfix/private/auth {
    mode = 0660
    user = postfix
    group = postfix
  }
}
protocol lmtp {
  postmaster_address = postmaster@%[3]s
  mail_plugins = quota sieve
}
protocol imap {
  mail_plugins = quota imap_quota
}
plugin {
  quota = maildir:Mailbox
  quota_grace = 10%%%%
  sieve_before = %[4]s
}
`, mailTLS, mailRoot, m.Host, sieve, listen)
	return changeFiles(map[string]fileChange{
		dovecotConf: {[]byte(conf), 0o644},
		// Dovecot's own sample config is left out completely, so what runs is
		// exactly the file above.
		"/etc/dovecot/dovecot.conf": {[]byte(mailMark + ".\n!include " + dovecotConf + "\n"), 0o644},
	}, func() error {
		if _, err := run(ctx, "doveconf", "-n"); err != nil {
			return err
		}
		if _, err := run(ctx, "sievec", sieve); err != nil {
			return err
		}
		return startService(ctx, "dovecot")
	})
}

// startService makes a service run with its new config, now and after boot.
func startService(ctx context.Context, name string) error {
	_, err1 := run(ctx, "systemctl", "enable", "--quiet", name)
	_, err2 := run(ctx, "systemctl", "reload-or-restart", name)
	return errors.Join(err1, err2)
}

func boxesOnDisk() []string {
	var out []string
	ds, _ := os.ReadDir(mailRoot)
	for _, d := range ds {
		if !wire.ValidHost(d.Name()) {
			continue
		}
		us, _ := os.ReadDir(filepath.Join(mailRoot, d.Name()))
		for _, u := range us {
			if a := u.Name() + "@" + d.Name(); u.IsDir() && wire.ValidAddress(a) {
				out = append(out, a)
			}
		}
	}
	return out
}

func trashBox(address string) error {
	if !exists(boxDir(address)) {
		return nil
	}
	return os.Rename(boxDir(address), filepath.Join(mailTrash, time.Now().UTC().Format("20060102150405")+"-"+address))
}

func trashedBox(address string) string {
	es, _ := os.ReadDir(mailTrash)
	for _, e := range slices.Backward(es) {
		if _, a, _ := strings.Cut(e.Name(), "-"); a == address {
			return filepath.Join(mailTrash, e.Name())
		}
	}
	return ""
}

func purgeMail(limit time.Time) {
	es, _ := os.ReadDir(mailTrash)
	for _, e := range es {
		s, _, _ := strings.Cut(e.Name(), "-")
		if at, err := time.Parse("20060102150405", s); err == nil && at.Before(limit) {
			os.RemoveAll(filepath.Join(mailTrash, e.Name()))
		}
	}
}

// dkimKey returns the DNS text for a domain's signing key, making the key on
// first use. The private half never leaves the server, except in its backups.
func dkimKey(domain string) (string, error) {
	u, err := user.Lookup("_rspamd")
	if err != nil {
		return "", err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	if err := os.MkdirAll(dkimDir, 0o750); err != nil {
		return "", err
	}
	if err := os.Chown(dkimDir, uid, gid); err != nil {
		return "", err
	}
	file := filepath.Join(dkimDir, domain+"."+wire.DKIMSelector+".key")
	var key *rsa.PrivateKey
	b, err := os.ReadFile(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			return "", err
		}
		b = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
		if err := writeAtomic(file, b, 0o440, uid, gid); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	default:
		p, _ := pem.Decode(b)
		if p == nil {
			return "", errors.New("the signing key of " + domain + " is damaged")
		}
		if key, err = x509.ParsePKCS1PrivateKey(p.Bytes); err != nil {
			return "", err
		}
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	return "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(pub), err
}

func applyRspamd(ctx context.Context) error {
	files := map[string]fileChange{
		"/etc/rspamd/local.d/dkim_signing.conf": {fmt.Appendf(nil, "%s.\npath = \"%s/$domain.$selector.key\";\nselector = \"%s\";\nallow_username_mismatch = true;\nuse_esld = false;\n", mailMark, dkimDir, wire.DKIMSelector), 0o644},
		"/etc/rspamd/local.d/worker-proxy.inc":  {[]byte(mailMark + ".\nbind_socket = \"127.0.0.1:11332\";\nmilter = yes;\ntimeout = 60s;\nupstream \"local\" {\n  default = yes;\n  self_scan = yes;\n}\ncount = 1;\n"), 0o644},
		// The scanning is done by the proxy above, so the separate worker and
		// the web page would only use memory.
		"/etc/rspamd/local.d/worker-normal.inc":     {[]byte(mailMark + ".\nenabled = false;\n"), 0o644},
		"/etc/rspamd/local.d/worker-controller.inc": {[]byte(mailMark + ".\nbind_socket = \"127.0.0.1:11334\";\ncount = 1;\n"), 0o644},
	}
	return changeFiles(files, func() error {
		if _, err := run(ctx, "rspamadm", "configtest"); err != nil {
			return err
		}
		_, err1 := run(ctx, "systemctl", "enable", "--quiet", "rspamd")
		_, err2 := run(ctx, "systemctl", "restart", "rspamd")
		return errors.Join(err1, err2)
	})
}

func applyPostfix(ctx context.Context, m wire.MailSetup, line func(string)) error {
	host, _ := os.Hostname()
	if !strings.Contains(host, ".") {
		host += ".localdomain"
	}
	r, s := m.Relay, m.Server
	if s != nil {
		host = s.Host
	}
	var b strings.Builder
	fmt.Fprintf(&b, `%s. Changes here are overwritten.
compatibility_level = 3.6
myhostname = %s
mydestination =
inet_protocols = all
mynetworks = 127.0.0.0/8 [::1]/128
alias_maps =
biff = no
smtp_tls_CAfile = /etc/ssl/certs/ca-certificates.crt
smtp_tls_loglevel = 1
smtpd_banner = $myhostname ESMTP
disable_vrfy_command = yes
`, mailMark, host)
	files := map[string]fileChange{}
	if r.Host != "" {
		hop := fmt.Sprintf("[%s]:%d", r.Host, r.Port)
		wrapper := map[bool]string{true: "yes", false: "no"}[r.Port == 465]
		// All mail leaves through the relay, over a checked TLS connection.
		fmt.Fprintf(&b, "relayhost = %s\nsmtp_tls_security_level = secure\nsmtp_tls_wrappermode = %s\n", hop, wrapper)
		if r.User != "" {
			b.WriteString("smtp_sasl_auth_enable = yes\nsmtp_sasl_password_maps = hash:/etc/postfix/iwos-sasl\nsmtp_sasl_security_options = noanonymous\n")
		}
		files["/etc/postfix/iwos-sasl"] = fileChange{[]byte(hop + " " + r.User + ":" + r.Password + "\n"), 0o600}
	} else {
		b.WriteString("smtp_tls_security_level = may\n")
	}
	maps := []string{}
	if s == nil {
		b.WriteString("inet_interfaces = loopback-only\nmaximal_queue_lifetime = 1d\nsender_canonical_classes = envelope_sender, header_sender\nsender_canonical_maps = regexp:/etc/postfix/iwos-sender\n")
		files["/etc/postfix/iwos-sender"] = fileChange{[]byte("/.+/ " + r.From + "\n"), 0o644}
	} else {
		var domains, boxes, aliases, senders strings.Builder
		owner := map[string][]string{} // who may send as an address
		for _, d := range s.Domains {
			domains.WriteString(d + " ok\n")
		}
		for _, x := range s.Boxes {
			boxes.WriteString(x.Address + " ok\n")
			// Listed before a catch-all, so that one doesn't take its mail.
			aliases.WriteString(x.Address + " " + x.Address + "\n")
			owner[x.Address] = append(owner[x.Address], x.Address)
		}
		for _, x := range s.Aliases {
			for _, t := range x.To {
				owner[x.From] = append(owner[x.From], t)
			}
			to := x.To
			if _, isBox := owner[x.From]; isBox && slices.ContainsFunc(s.Boxes, func(y wire.Mailbox) bool { return y.Address == x.From }) {
				continue // written below, together with the mailbox itself
			}
			aliases.WriteString(x.From + " " + strings.Join(to, ", ") + "\n")
		}
		text := aliases.String()
		for _, x := range s.Aliases { // a mailbox that also forwards keeps its copy
			if slices.ContainsFunc(s.Boxes, func(y wire.Mailbox) bool { return y.Address == x.From }) {
				text = strings.Replace(text, x.From+" "+x.From+"\n", x.From+" "+strings.Join(append([]string{x.From}, x.To...), ", ")+"\n", 1)
			}
		}
		for a, o := range owner {
			senders.WriteString(a + " " + strings.Join(o, ", ") + "\n")
		}
		files["/etc/postfix/iwos-domains"] = fileChange{[]byte(domains.String()), 0o644}
		files["/etc/postfix/iwos-boxes"] = fileChange{[]byte(boxes.String()), 0o644}
		files["/etc/postfix/iwos-aliases"] = fileChange{[]byte(text), 0o644}
		files["/etc/postfix/iwos-senders"] = fileChange{[]byte(senders.String()), 0o644}
		maps = append(maps, "iwos-domains", "iwos-boxes", "iwos-aliases", "iwos-senders")
		fmt.Fprintf(&b, `inet_interfaces = all
smtpd_tls_cert_file = %[1]s/cert.pem
smtpd_tls_key_file = %[1]s/key.pem
smtpd_tls_security_level = may
smtpd_tls_auth_only = yes
smtpd_tls_mandatory_protocols = >=TLSv1.2
smtpd_tls_loglevel = 1
smtpd_sasl_type = dovecot
smtpd_sasl_path = private/auth
smtpd_helo_required = yes
smtpd_forbid_bare_newline = yes
smtpd_forbid_bare_newline_exclusions = $mynetworks
smtpd_relay_restrictions = permit_mynetworks, permit_sasl_authenticated, reject_unauth_destination
smtpd_recipient_restrictions = reject_non_fqdn_recipient, reject_unknown_recipient_domain, permit_mynetworks, permit_sasl_authenticated, reject_unauth_destination
smtpd_client_connection_rate_limit = 60
smtpd_milters = inet:127.0.0.1:11332
non_smtpd_milters = inet:127.0.0.1:11332
milter_default_action = accept
milter_protocol = 6
virtual_transport = lmtp:unix:private/dovecot-lmtp
virtual_mailbox_domains = hash:/etc/postfix/iwos-domains
virtual_mailbox_maps = hash:/etc/postfix/iwos-boxes
virtual_alias_maps = hash:/etc/postfix/iwos-aliases
smtpd_sender_login_maps = hash:/etc/postfix/iwos-senders
message_size_limit = 52428800
mailbox_size_limit = 0
virtual_mailbox_limit = 0
recipient_delimiter = +
`, mailTLS)
	}
	files[postfixConf] = fileChange{[]byte(b.String()), 0o644}
	if s != nil {
		const from = "  -o smtpd_sasl_auth_enable=yes\n  -o smtpd_client_restrictions=permit_sasl_authenticated,reject\n  -o smtpd_sender_restrictions=reject_sender_login_mismatch\n  -o milter_macro_daemon_name=ORIGINATING\n"
		def := readFile("/usr/share/postfix/master.cf.dist")
		if def == "" {
			return errors.New("Postfix's own files are missing")
		}
		files["/etc/postfix/master.cf"] = fileChange{[]byte(def + "\n" + mailMark + ".\nsubmission inet n - y - - smtpd\n  -o syslog_name=postfix/submission\n  -o smtpd_tls_security_level=encrypt\n" + from +
			"submissions inet n - y - - smtpd\n  -o syslog_name=postfix/submissions\n  -o smtpd_tls_wrappermode=yes\n" + from), 0o644}
	}
	return changeFiles(files, func() error {
		if r.Host != "" {
			maps = append(maps, "iwos-sasl")
		}
		for _, n := range maps {
			if _, err := run(ctx, "postmap", "hash:/etc/postfix/"+n); err != nil {
				return err
			}
		}
		if _, err := run(ctx, "postfix", "check"); err != nil {
			return err
		}
		_, err1 := run(ctx, "systemctl", "enable", "--quiet", "postfix")
		_, err2 := run(ctx, "systemctl", "restart", "postfix")
		if err := errors.Join(err1, err2); err != nil {
			return err
		}
		if r.Host != "" {
			line("Mail leaves through " + r.Host)
		} else {
			line("Mail leaves directly from this server")
		}
		return nil
	})
}

func testMail(ctx context.Context, m wire.MailSetup, line func(string)) error {
	from := m.Relay.From
	if m.Server != nil {
		from = "postmaster@" + m.Server.Host
		if len(m.Server.Domains) > 0 {
			from = "postmaster@" + m.Server.Domains[0]
		}
	}
	id := randomHex(8)
	msg := "From: " + from + "\nTo: " + m.Relay.Test + "\nSubject: Test mail " + id + "\n\nMail from this server works.\n"
	if err := pipe(ctx, strings.NewReader(msg), io.Discard, nil, "/usr/sbin/sendmail", "-i", "-f", from, "--", m.Relay.Test); err != nil {
		return err
	}
	for range 30 {
		time.Sleep(time.Second)
		q, err := mailQueue(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(q, func(x wire.QueuedMail) bool { return x.To == m.Relay.Test && x.From == from })
		if i < 0 {
			line("A test mail to " + m.Relay.Test + " was accepted. Check that it didn't land in spam.")
			return nil
		}
		if q[i].Reason != "" {
			_, _ = run(ctx, "postsuper", "-d", q[i].ID)
			return errors.New("the test mail didn't go out: " + q[i].Reason)
		}
	}
	return errors.New("the test mail is still waiting; look at the queue in a few minutes")
}

func mailQueue(ctx context.Context) ([]wire.QueuedMail, error) {
	out, err := run(ctx, "postqueue", "-j")
	if err != nil {
		return nil, err
	}
	q := []wire.QueuedMail{}
	for l := range strings.Lines(out) {
		var e struct {
			ID         string `json:"queue_id"`
			At         int64  `json:"arrival_time"`
			Bytes      int64  `json:"message_size"`
			Sender     string `json:"sender"`
			Recipients []struct {
				Address string `json:"address"`
				Reason  string `json:"delay_reason"`
			} `json:"recipients"`
		}
		if json.Unmarshal([]byte(l), &e) != nil || e.ID == "" {
			continue
		}
		m := wire.QueuedMail{ID: e.ID, At: e.At, Bytes: e.Bytes, From: e.Sender}
		var to []string
		for _, r := range e.Recipients {
			to = append(to, r.Address)
			if m.Reason == "" {
				m.Reason = r.Reason
			}
		}
		m.To = strings.Join(to, ", ")
		if q = append(q, m); len(q) == 1000 {
			break
		}
	}
	return q, nil
}

func (a *Agent) mailStatus(ctx context.Context) (*wire.MailStatus, error) {
	s := &wire.MailStatus{Services: []wire.Service{}, Queue: []wire.QueuedMail{}, Usage: map[string]int64{}, Trashed: []string{}}
	if !strings.HasPrefix(readFile(postfixConf), mailMark) {
		return s, nil
	}
	for _, n := range []string{"postfix", "dovecot", "rspamd"} {
		if n != "postfix" && !exists(dovecotConf) {
			continue
		}
		unit := n
		if n == "postfix" && exists("/usr/lib/systemd/system/postfix@.service") {
			unit = "postfix@-" // the plain name only starts this one
		}
		p, err := show(ctx, unit, "ActiveState", "SubState", "MemoryCurrent", "ActiveEnterTimestamp")
		if err != nil {
			return nil, err
		}
		s.Services = append(s.Services, wire.Service{Name: n, Active: p["ActiveState"], Sub: p["SubState"], Memory: memory(p), Since: p["ActiveEnterTimestamp"]})
	}
	if active(ctx, "postfix") {
		q, err := mailQueue(ctx)
		if err != nil {
			return nil, err
		}
		s.Queue = q
	}
	for _, b := range boxesOnDisk() {
		var n int64
		_ = filepath.WalkDir(boxDir(b), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if in, err := d.Info(); err == nil {
					n += in.Size()
				}
			}
			return nil
		})
		s.Usage[b] = n
	}
	es, _ := os.ReadDir(mailTrash)
	for _, e := range es {
		if _, ad, ok := strings.Cut(e.Name(), "-"); ok && !slices.Contains(s.Trashed, ad) {
			s.Trashed = append(s.Trashed, ad)
		}
	}
	if exists(dovecotConf) {
		// Hosting companies often block this port, so mail only waits in the queue.
		if c, err := net.DialTimeout("tcp", a.MailProbe, 4*time.Second); err == nil {
			s.Port25 = true
			c.Close()
		}
	}
	return s, nil
}

var queueID = regexp.MustCompile(`^[A-Za-z0-9]{6,30}$`)

func mailQueueAction(ctx context.Context, q wire.MailQueue) error {
	if q.ID != "" && !queueID.MatchString(q.ID) {
		return errors.New("that isn't a queued mail")
	}
	switch {
	case q.Action == "retry" && q.ID == "":
		_, err := run(ctx, "postqueue", "-f")
		return err
	case q.Action == "retry":
		_, err := run(ctx, "postqueue", "-i", q.ID)
		return err
	case q.Action == "delete" && q.ID != "":
		_, err := run(ctx, "postsuper", "-d", q.ID)
		return err
	}
	return errors.New("only retry and delete are allowed")
}

func mailLogs(ctx context.Context, emit func(any) error) error {
	err := stream(ctx, func(l string) { _ = emit(wire.LogLine{Line: l}) },
		"journalctl", "--no-pager", "-o", "short-iso", "--no-hostname", "-n", "300", "-f", "-u", "postfix*", "-u", "dovecot")
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// --- mail backups: every mailbox and the signing keys

func (a *Agent) backupMail(ctx context.Context, b wire.MailBackup, emit func(any) error) (*wire.BackupResult, error) {
	if !exists(mailRoot) {
		return nil, errors.New("this server has no mailboxes")
	}
	rs, err := a.restic(ctx, b.Repo)
	if err != nil {
		return nil, err
	}
	res := &wire.BackupResult{}
	if err := timed(emit, "Upload", func(line func(string)) error {
		if err := rs.Open(ctx); err != nil {
			return err
		}
		snap, err := rs.Backup(ctx, "iwos", "mail", []string{mailRoot, dkimDir}, []string{mailTrash}, line)
		if err == nil {
			res.New = *snap
		}
		return err
	}); err != nil {
		return nil, err
	}
	return res, timed(emit, "Clear old backups", func(line func(string)) error {
		left, err := rs.Prune(ctx, "mail", b.Keep)
		if err != nil {
			line("Warning: " + err.Error())
			return nil
		}
		res.Left = left
		return nil
	})
}

// restoreMail puts one mailbox back as it was. What is there now goes to the
// trash.
func (a *Agent) restoreMail(ctx context.Context, r wire.MailRestore, emit func(any) error) error {
	if !wire.ValidSnapshot(r.Snapshot) || !wire.ValidAddress(r.Address) {
		return errors.New("bad restore request")
	}
	if !strings.Contains("\n"+readFile("/etc/dovecot/iwos-users"), "\n"+r.Address+":") {
		return errors.New("add the mailbox " + r.Address + " first, then restore its mail")
	}
	unlock, err := a.lock("/system")
	if err != nil {
		return errors.New("another change to this server is still running")
	}
	defer unlock()
	uid, gid, err := vmail(ctx)
	if err != nil {
		return err
	}
	rs, err := a.restic(ctx, r.Repo)
	if err != nil {
		return err
	}
	return timed(emit, "Restore "+r.Address, func(line func(string)) error {
		tmp, err := os.MkdirTemp(mailTrash, "restore-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if _, err := rs.Output(ctx, "restore", "--quiet", r.Snapshot+":"+boxDir(r.Address), "--target", tmp+"/box"); err != nil {
			return err
		}
		if err := filepath.WalkDir(tmp+"/box", func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(p, uid, gid)
		}); err != nil {
			return err
		}
		_, _ = run(ctx, "doveadm", "kick", r.Address)
		if err := trashBox(r.Address); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(boxDir(r.Address)), 0o750); err != nil {
			return err
		}
		if err := errors.Join(os.Chown(filepath.Dir(boxDir(r.Address)), uid, gid), os.Rename(tmp+"/box", boxDir(r.Address))); err != nil {
			return err
		}
		line("Done. The mail that was there before is in the trash.")
		return nil
	})
}
