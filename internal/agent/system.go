package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const (
	sshdConf    = "/etc/ssh/sshd_config.d/00-iwos.conf" // the first value sshd reads wins
	jailConf    = "/etc/fail2ban/jail.d/iwos.local"
	updatesConf = "/etc/apt/apt.conf.d/52iwos-updates"
	swapFile    = "/swapfile.iwos"
	agentBin    = "/usr/local/bin/iwos-agent"
)

func active(ctx context.Context, service string) bool {
	_, err := run(ctx, "systemctl", "is-active", "--quiet", service)
	return err == nil
}

// sshd returns the settings sshd really uses, after all its config files.
func sshd(ctx context.Context) map[string][]string {
	m := map[string][]string{}
	_ = os.MkdirAll("/run/sshd", 0o755) // sshd -T wants it even before the first login
	out, _ := run(ctx, "/usr/sbin/sshd", "-T")
	for l := range strings.Lines(out) {
		k, v, _ := strings.Cut(strings.TrimSpace(l), " ")
		m[k] = append(m[k], v)
	}
	return m
}

func sshPorts(m map[string][]string) []int {
	var out []int
	for _, v := range m["port"] {
		if n, err := strconv.Atoi(v); err == nil {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		out = []int{22}
	}
	return out
}

// hasKeys reports whether someone who can administer the server has a key.
func hasKeys(ctx context.Context) bool {
	homes := []string{"/root"}
	out, _ := run(ctx, "getent", "group", "sudo")
	if f := strings.Split(strings.TrimSpace(out), ":"); len(f) == 4 {
		for u := range strings.SplitSeq(f[3], ",") {
			if u != "" {
				homes = append(homes, "/home/"+u)
			}
		}
	}
	for _, h := range homes {
		for l := range strings.Lines(readFile(h + "/.ssh/authorized_keys")) {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				return true
			}
		}
	}
	return false
}

func webMode(rules []string) string {
	mode := "none"
	for _, r := range rules {
		if !strings.Contains(r, "comment 'iwos-web'") {
			continue
		}
		if !strings.Contains(r, " from ") {
			return "all"
		}
		mode = "cloudflare"
	}
	return mode
}

func ufwRules(ctx context.Context) []string {
	out, _ := run(ctx, "ufw", "show", "added")
	rules := []string{}
	for l := range strings.Lines(out) {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "ufw ") {
			rules = append(rules, l)
		}
	}
	return rules
}

var ruleFrom = regexp.MustCompile(` from (\S+) `)

func (a *Agent) security(ctx context.Context) (*wire.Security, error) {
	cfg := sshd(ctx)
	is := func(k, v string) bool { return len(cfg[k]) > 0 && cfg[k][0] == v }
	s := &wire.Security{SSHFrom: []string{}, Web: "all", SSHPort: sshPorts(cfg)[0], HasKeys: hasKeys(ctx), Rules: []string{},
		SSHKeysOnly: is("passwordauthentication", "no") && is("kbdinteractiveauthentication", "no"), Fail2ban: active(ctx, "fail2ban")}
	if exists("/usr/sbin/ufw") {
		st, _ := run(ctx, "ufw", "status")
		s.Firewall = strings.Contains(st, "Status: active")
		s.Rules = ufwRules(ctx)
		if s.Firewall {
			s.Web = webMode(s.Rules)
		}
		for _, r := range s.Rules {
			if m := ruleFrom.FindStringSubmatch(r); m != nil && strings.Contains(r, "comment 'iwos-ssh'") && !slices.Contains(s.SSHFrom, m[1]) {
				s.SSHFrom = append(s.SSHFrom, m[1])
			}
		}
	}
	apt, _ := run(ctx, "apt-config", "dump")
	val := func(key string) string {
		_, v, _ := strings.Cut(apt, "\n"+key+` "`)
		v, _, _ = strings.Cut(v, `"`)
		return v
	}
	s.AutoUpdates = val("APT::Periodic::Unattended-Upgrade") == "1" && exists("/usr/bin/unattended-upgrade")
	if val("Unattended-Upgrade::Automatic-Reboot") == "true" {
		s.RebootAt = val("Unattended-Upgrade::Automatic-Reboot-Time")
	}
	if in, err := os.Stat(swapFile); err == nil {
		s.SwapMB = int(in.Size() >> 20)
	}
	s.Timezone = "UTC"
	if l, err := os.Readlink("/etc/localtime"); err == nil {
		if _, z, ok := strings.Cut(l, "zoneinfo/"); ok {
			s.Timezone = strings.TrimPrefix(z, "Etc/")
		}
	}
	s.Hostname, _ = os.Hostname()
	return s, nil
}

func (a *Agent) applySecurity(ctx context.Context, s wire.Security, emit func(any) error) error {
	if err := s.Validate(); err != nil {
		return err
	}
	unlock, err := a.lock("/system")
	if err != nil {
		return errors.New("another change to this server is still running")
	}
	defer unlock()
	cur, err := a.security(ctx)
	if err != nil {
		return err
	}
	if s.SSHKeysOnly && !cur.SSHKeysOnly && !cur.HasKeys {
		return errors.New("nobody who can manage this server has an SSH key on it yet, so turning passwords off would lock you out")
	}
	var need []string
	for _, p := range []struct {
		want bool
		bin  string
		pkg  string
	}{{s.Firewall, "/usr/sbin/ufw", "ufw"}, {s.Fail2ban, "/usr/bin/fail2ban-server", "fail2ban"}, {s.AutoUpdates, "/usr/bin/unattended-upgrade", "unattended-upgrades"}} {
		if p.want && !exists(p.bin) {
			need = append(need, p.pkg)
		}
	}
	if len(need) > 0 {
		if err := timed(emit, "Packages", func(line func(string)) error {
			if err := apt(ctx, line, "update"); err != nil {
				return err
			}
			return aptInstall(ctx, line, need...)
		}); err != nil {
			return err
		}
	}
	if err := timed(emit, "Firewall", func(line func(string)) error { return applyFirewall(ctx, s, line) }); err != nil {
		return err
	}
	if s.SSHKeysOnly != cur.SSHKeysOnly {
		if err := timed(emit, "SSH", func(line func(string)) error {
			ch := fileChange{}
			if s.SSHKeysOnly {
				ch = fileChange{[]byte("# Managed by iwos-agent.\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\n"), 0o644}
			}
			err := changeFiles(map[string]fileChange{sshdConf: ch}, func() error {
				if _, err := run(ctx, "/usr/sbin/sshd", "-t"); err != nil {
					return err
				}
				_, err := run(ctx, "systemctl", "try-reload-or-restart", "ssh")
				return err
			})
			if err != nil {
				return err
			}
			if now := sshd(ctx); s.SSHKeysOnly && (len(now["passwordauthentication"]) == 0 || now["passwordauthentication"][0] != "no") {
				return errors.New("another SSH config file still allows passwords")
			}
			line("Changed. People who are signed in now stay signed in.")
			return nil
		}); err != nil {
			return err
		}
	}
	if s.Fail2ban || cur.Fail2ban {
		if err := timed(emit, "Fail2ban", func(line func(string)) error {
			if !s.Fail2ban {
				_, err := run(ctx, "systemctl", "disable", "--now", "fail2ban")
				return err
			}
			text := "# Managed by iwos-agent.\n[sshd]\nenabled = true\nbackend = systemd\nmaxretry = 5\nfindtime = 10m\nbantime = 1h\n"
			if err := writeAtomic(jailConf, []byte(text), 0o644, 0, 0); err != nil {
				return err
			}
			_, err1 := run(ctx, "systemctl", "enable", "fail2ban")
			_, err2 := run(ctx, "systemctl", "restart", "fail2ban")
			return errors.Join(err1, err2)
		}); err != nil {
			return err
		}
	}
	return timed(emit, "System", func(line func(string)) error {
		on := "0"
		if s.AutoUpdates {
			on = "1"
		}
		text := fmt.Sprintf("// Managed by iwos-agent.\nAPT::Periodic::Update-Package-Lists \"%[1]s\";\nAPT::Periodic::Unattended-Upgrade \"%[1]s\";\nUnattended-Upgrade::Automatic-Reboot \"%[2]t\";\n", on, s.RebootAt != "")
		if s.RebootAt != "" {
			text += fmt.Sprintf("Unattended-Upgrade::Automatic-Reboot-Time \"%s\";\n", s.RebootAt)
		}
		if err := writeAtomic(updatesConf, []byte(text), 0o644, 0, 0); err != nil {
			return err
		}
		if s.SwapMB != cur.SwapMB {
			if err := setSwap(ctx, s.SwapMB); err != nil {
				return err
			}
			line(fmt.Sprintf("Swap is now %d MB", s.SwapMB))
		}
		if s.Timezone != cur.Timezone {
			zone := "/usr/share/zoneinfo/" + s.Timezone
			if s.Timezone == "UTC" {
				zone = "/usr/share/zoneinfo/Etc/UTC"
			}
			if !exists(zone) {
				if err := aptInstall(ctx, line, "tzdata"); err != nil {
					return err
				}
			}
			if !exists(zone) {
				return fmt.Errorf("there is no time zone called %s", s.Timezone)
			}
			if err := errors.Join(relink(zone, "/etc/localtime"), writeAtomic("/etc/timezone", []byte(s.Timezone+"\n"), 0o644, 0, 0)); err != nil {
				return err
			}
			_, _ = run(ctx, "systemctl", "try-restart", "cron")
			line("Time zone is now " + s.Timezone)
		}
		if s.Hostname != cur.Hostname {
			if _, err := run(ctx, "hostnamectl", "set-hostname", "--", s.Hostname); err != nil {
				return err
			}
			if exists("/etc/cloud/cloud.cfg.d") { // or the next boot puts the old name back
				_ = writeAtomic("/etc/cloud/cloud.cfg.d/99-iwos.cfg", []byte("preserve_hostname: true\n"), 0o644, 0, 0)
			}
			if h := readFile("/etc/hosts"); !strings.Contains(h, s.Hostname) {
				f, err := os.OpenFile("/etc/hosts", os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(f, "127.0.1.1 %s\n", s.Hostname)
				if err = errors.Join(err, f.Close()); err != nil {
					return err
				}
			}
			line("Hostname is now " + s.Hostname)
		}
		return nil
	})
}

// firewallRules are the ones the panel looks after. Rules people added by hand
// carry no iwos comment and are left alone.
func firewallRules(s wire.Security, ports []int) [][]string {
	var out [][]string
	for _, p := range ports {
		port := strconv.Itoa(p)
		if len(s.SSHFrom) == 0 {
			out = append(out, []string{"allow", port + "/tcp", "comment", "iwos-ssh"})
		}
		for _, from := range s.SSHFrom {
			out = append(out, []string{"allow", "from", from, "to", "any", "port", port, "proto", "tcp", "comment", "iwos-ssh"})
		}
	}
	switch s.Web {
	case "all":
		out = append(out, []string{"allow", "80,443/tcp", "comment", "iwos-web"})
	case "cloudflare":
		for _, r := range wire.CloudflareRanges {
			out = append(out, []string{"allow", "from", r, "to", "any", "port", "80,443", "proto", "tcp", "comment", "iwos-web"})
		}
	}
	return out
}

func ruleText(r []string) string {
	return "ufw " + strings.Join(r[:len(r)-1], " ") + " '" + r[len(r)-1] + "'"
}

func applyFirewall(ctx context.Context, s wire.Security, line func(string)) error {
	if !exists("/usr/sbin/ufw") {
		return nil
	}
	if !s.Firewall {
		_, err := run(ctx, "ufw", "disable")
		line("The firewall is off")
		return err
	}
	want := map[string]bool{}
	for _, r := range firewallRules(s, sshPorts(sshd(ctx))) { // new rules first, so nothing is cut off in between
		if _, err := run(ctx, "ufw", r...); err != nil {
			return err
		}
		want[ruleText(r)] = true
	}
	for _, have := range ufwRules(ctx) {
		if !strings.Contains(have, "comment 'iwos-") || want[have] {
			continue
		}
		rule, _, _ := strings.Cut(strings.TrimPrefix(have, "ufw "), " comment ")
		if _, err := run(ctx, "ufw", append([]string{"--force", "delete"}, strings.Fields(rule)...)...); err != nil {
			return err
		}
	}
	if _, err := run(ctx, "ufw", "default", "deny", "incoming"); err != nil {
		return err
	}
	if _, err := run(ctx, "ufw", "--force", "enable"); err != nil {
		return err
	}
	line(fmt.Sprintf("On, with %d rules", len(ufwRules(ctx))))
	return nil
}

func setSwap(ctx context.Context, mb int) error {
	if exists(swapFile) {
		_, _ = run(ctx, "swapoff", swapFile)
		if err := os.Remove(swapFile); err != nil {
			return err
		}
	}
	var keep []string
	for l := range strings.Lines(readFile("/etc/fstab")) {
		if !strings.HasPrefix(l, swapFile+" ") {
			keep = append(keep, strings.TrimRight(l, "\n"))
		}
	}
	if mb > 0 {
		var free uint64
		if v, err := diskFree("/"); err == nil {
			free = v
		}
		if free < uint64(mb+1024)<<20 {
			return errors.New("there isn't enough free disk space for that much swap")
		}
		for _, c := range [][]string{{"fallocate", "-l", fmt.Sprintf("%dM", mb), swapFile}, {"chmod", "600", swapFile}, {"mkswap", swapFile}, {"swapon", swapFile}} {
			if _, err := run(ctx, c[0], c[1:]...); err != nil {
				os.Remove(swapFile)
				return err
			}
		}
		keep = append(keep, swapFile+" none swap sw 0 0")
	}
	return writeAtomic("/etc/fstab", []byte(strings.Join(keep, "\n")+"\n"), 0o644, 0, 0)
}

func reboot(ctx context.Context) error {
	_, err := run(ctx, "systemd-run", "--quiet", "--on-active=2", "systemctl", "reboot")
	return err
}

// --- outgoing mail

const mailMark = "# Managed by iwos-agent"

func (a *Agent) applyMail(ctx context.Context, m wire.MailRelay, emit func(any) error) error {
	if err := m.Validate(); err != nil {
		return err
	}
	unlock, err := a.lock("/system")
	if err != nil {
		return errors.New("another change to this server is still running")
	}
	defer unlock()
	const main = "/etc/postfix/main.cf"
	if exists(main) && !strings.HasPrefix(readFile(main), mailMark) {
		return errors.New("Postfix was already set up on this server by hand, so the panel leaves it alone")
	}
	if m.Host == "" {
		if exists(main) {
			_, err := run(ctx, "systemctl", "disable", "--now", "postfix")
			return err
		}
		return nil
	}
	return timed(emit, "Mail", func(line func(string)) error {
		if !exists("/usr/sbin/postfix") {
			if err := apt(ctx, line, "update"); err != nil {
				return err
			}
			if err := pipe(ctx, strings.NewReader("postfix postfix/main_mailer_type select No configuration\n"), io.Discard, nil, "debconf-set-selections"); err != nil {
				return err
			}
			if err := aptInstall(ctx, line, "postfix", "libsasl2-modules", "ca-certificates"); err != nil {
				return err
			}
		}
		host, _ := os.Hostname()
		if !strings.Contains(host, ".") {
			host += ".localdomain"
		}
		hop := fmt.Sprintf("[%s]:%d", m.Host, m.Port)
		wrapper := "no"
		if m.Port == 465 {
			wrapper = "yes"
		}
		// Only programs on this server can hand in mail, and all of it leaves
		// through the relay over a checked TLS connection.
		text := fmt.Sprintf(`%s. Changes here are overwritten.
compatibility_level = 3.6
myhostname = %s
mydestination =
inet_interfaces = loopback-only
mynetworks = 127.0.0.0/8 [::1]/128
relayhost = %s
smtp_sasl_auth_enable = %s
smtp_sasl_password_maps = hash:/etc/postfix/iwos-sasl
smtp_sasl_security_options = noanonymous
smtp_tls_security_level = secure
smtp_tls_wrappermode = %s
smtp_tls_CAfile = /etc/ssl/certs/ca-certificates.crt
sender_canonical_classes = envelope_sender, header_sender
sender_canonical_maps = regexp:/etc/postfix/iwos-sender
alias_maps =
maximal_queue_lifetime = 1d
`, mailMark, host, hop, map[bool]string{true: "yes", false: "no"}[m.User != ""], wrapper)
		if err := errors.Join(
			writeAtomic("/etc/postfix/iwos-sasl", []byte(hop+" "+m.User+":"+m.Password+"\n"), 0o600, 0, 0),
			writeAtomic("/etc/postfix/iwos-sender", []byte("/.+/ "+m.From+"\n"), 0o644, 0, 0),
			writeAtomic(main, []byte(text), 0o644, 0, 0),
		); err != nil {
			return err
		}
		if _, err := run(ctx, "postmap", "hash:/etc/postfix/iwos-sasl"); err != nil {
			return err
		}
		if _, err := run(ctx, "postfix", "check"); err != nil {
			return err
		}
		_, err1 := run(ctx, "systemctl", "enable", "postfix")
		_, err2 := run(ctx, "systemctl", "restart", "postfix")
		if err := errors.Join(err1, err2); err != nil {
			return err
		}
		line("Mail from this server now goes out through " + m.Host)
		if m.Test == "" {
			return nil
		}
		msg := "To: " + m.Test + "\nSubject: Test mail from " + host + "\n\nMail from this server works.\n"
		if err := pipe(ctx, strings.NewReader(msg), io.Discard, nil, "/usr/sbin/sendmail", "-t", "-i"); err != nil {
			return err
		}
		for range 20 {
			time.Sleep(time.Second)
			q, err := run(ctx, "postqueue", "-j")
			if err != nil {
				return err
			}
			if strings.TrimSpace(q) == "" {
				line("The mail server accepted a test mail to " + m.Test)
				return nil
			}
			var e struct {
				Recipients []struct {
					Reason string `json:"delay_reason"`
				}
			}
			if json.Unmarshal([]byte(strings.SplitN(q, "\n", 2)[0]), &e) == nil && len(e.Recipients) > 0 && e.Recipients[0].Reason != "" {
				_, _ = run(ctx, "postsuper", "-d", "ALL")
				return errors.New("the test mail didn't go out: " + e.Recipients[0].Reason)
			}
		}
		return errors.New("the test mail is still waiting after 20 seconds")
	})
}

// --- the agent itself

func (a *Agent) pending() string { return a.file("update-pending") }

// update replaces the running agent. If the new one can't reach the panel
// within three minutes, a timer that doesn't depend on it puts the old one back.
func (a *Agent) update(ctx context.Context, u wire.AgentUpdate) error {
	if len(u.SHA256) != 64 {
		return errors.New("bad update")
	}
	var cfg config
	if err := json.Unmarshal([]byte(readFile(a.file("config.json"))), &cfg); err != nil {
		return err
	}
	tc, _, err := a.tlsConfig()
	if err != nil {
		return err
	}
	tr := &http.Transport{TLSClientConfig: tc}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+cfg.Panel+"/agent/"+runtime.GOARCH, nil)
	if err != nil {
		return err
	}
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 128<<20))
	if err != nil {
		return err
	}
	if h := sha256.Sum256(b); res.StatusCode != 200 || hex.EncodeToString(h[:]) != u.SHA256 {
		return errors.New("the new agent doesn't match its checksum")
	}
	next := agentBin + ".new"
	if err := writeAtomic(next, b, 0o755, 0, 0); err != nil {
		return err
	}
	if out, err := run(ctx, next, "version"); err != nil || strings.TrimSpace(out) != u.Version {
		os.Remove(next)
		return errors.New("the new agent doesn't run on this server")
	}
	old, err := os.ReadFile(agentBin)
	if err != nil {
		return err
	}
	if err := errors.Join(writeAtomic(agentBin+".old", old, 0o755, 0, 0), writeAtomic(a.pending(), []byte(u.Version), 0o600, 0, 0)); err != nil {
		return err
	}
	_, _ = run(ctx, "systemctl", "stop", "iwos-agent-rollback.timer")
	back := fmt.Sprintf("[ -e %[1]s ] && mv -f %[2]s.old %[2]s && rm -f %[1]s && systemctl restart iwos-agent; true", a.pending(), agentBin)
	if _, err := run(ctx, "systemd-run", "--quiet", "--collect", "--on-active=180", "--unit=iwos-agent-rollback", "/bin/sh", "-c", back); err != nil {
		return err
	}
	if err := os.Rename(next, agentBin); err != nil {
		return err
	}
	_, err = run(ctx, "systemd-run", "--quiet", "--collect", "--on-active=1", "systemctl", "restart", "iwos-agent")
	return err
}

// watchDown keeps an eye on what has failed, for the metrics.
func (a *Agent) watchDown(ctx context.Context) {
	for {
		out, err := run(ctx, "systemctl", "list-units", "--type=service", "--all", "--plain", "--no-legend", "--no-pager")
		if err == nil {
			down := []string{}
			for l := range strings.Lines(out) {
				f := strings.Fields(l)
				if len(f) > 3 && managed.MatchString(f[0]) && (f[2] == "failed" || f[3] == "auto-restart") {
					down = append(down, strings.TrimSuffix(f[0], ".service"))
				}
			}
			a.down.Store(&down)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Second):
		}
	}
}

func (a *Agent) sample(s *sampler) wire.Metrics {
	m := s.sample()
	if d := a.down.Load(); d != nil {
		m.Down = *d
	}
	m.Reboot = exists("/run/reboot-required")
	return m
}

func (a *Agent) resticTest(ctx context.Context, r wire.Repo) error {
	rs, err := a.restic(ctx, r)
	if err != nil {
		return err
	}
	return rs.Open(ctx)
}

func (a *Agent) backupForget(ctx context.Context, r wire.SnapshotRef) error {
	if !wire.ValidSnapshot(r.Snapshot) {
		return errors.New("bad backup")
	}
	rs, err := a.restic(ctx, r.Repo)
	if err != nil {
		return err
	}
	return rs.Forget(ctx, r.Snapshot)
}

func cleanName(p string) string { return strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)) }
