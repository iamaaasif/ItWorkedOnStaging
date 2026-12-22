package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const jailConf = "/etc/fail2ban/jail.d/zz-iwos.local"

// Behind Cloudflare the firewall only ever sees Cloudflare's addresses, so web
// visitors are blocked in Nginx, which knows the real ones.
const nginxAction = `# Managed by iwos-agent.
[Definition]
actionstart = touch <file>
actionflush = truncate -s 0 <file> && systemctl reload nginx
actionstop = truncate -s 0 <file> && systemctl reload nginx
actionban = grep -qxF 'deny <ip>;' <file> || echo 'deny <ip>;' >> <file>; systemctl reload nginx
actionunban = sed -i '\#^deny <ip>;$#d' <file> && systemctl reload nginx
[Init]
file = /etc/nginx/iwos/banned-<name>.conf
`

// A failed WordPress login answers 200, a good one redirects. A 401 counts only
// when a user name was sent, so APIs that answer 401 don't block their users.
const webFilter = `# Managed by iwos-agent.
[Definition]
failregex = ^<HOST> - \S+ \[\] "POST [^"]*/wp-login\.php[^"]*" (?:200|403|503) 
            ^<HOST> - \S+ \[\] "POST [^"]*/xmlrpc\.php[^"]*" 
            ^<HOST> - (?!- )\S+ \[\] "[^"]*" 401 
ignoreregex =
`

const scanFilter = `# Managed by iwos-agent.
[Definition]
failregex = ^<HOST> - \S+ \[\] "[A-Z]+ [^" ]*/(?:\.env|\.git/|\.aws/|\.svn/|wp-config\.php\.|phpmyadmin/|vendor/phpunit/|cgi-bin/)[^"]*" (?:403|404) 
ignoreregex =
`

// jailNames maps the panel's names to fail2ban's.
var jailNames = map[string][]string{"ssh": {"sshd"}, "web": {"iwos-web"}, "scan": {"iwos-scan"}, "mail": {"postfix", "postfix-sasl", "dovecot"}, "repeat": {"recidive"}}

func (a *Agent) guardFile() string { return a.file("guard.json") }

func (a *Agent) guard(ctx context.Context) (*wire.Guard, error) {
	g := &wire.Guard{Jails: []string{"ssh", "web", "scan", "mail", "repeat"}, MaxRetry: 5, FindMins: 10, BanMins: 60, Ignore: []string{}}
	_ = json.Unmarshal([]byte(readFile(a.guardFile())), g)
	g.On, g.State = active(ctx, "fail2ban"), []wire.Jail{}
	if !g.On {
		return g, nil
	}
	out, err := run(ctx, "fail2ban-client", "status")
	if err != nil {
		return nil, err
	}
	mine := map[string]bool{}
	if exists(jailConf) {
		for _, j := range g.Jails {
			for _, n := range jailNames[j] {
				mine[n] = true
			}
		}
	}
	_, names, _ := strings.Cut(out, "Jail list:")
	for n := range strings.SplitSeq(strings.TrimSpace(names), ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		st, err := run(ctx, "fail2ban-client", "status", n)
		if err != nil {
			return nil, err
		}
		g.State = append(g.State, parseJail(n, st, !mine[n]))
	}
	return g, nil
}

func parseJail(name, status string, external bool) wire.Jail {
	j := wire.Jail{Name: name, External: external, Banned: []string{}}
	for l := range strings.Lines(status) {
		k, v, ok := strings.Cut(strings.TrimLeft(strings.TrimSpace(l), "|`- "), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Currently failed":
			j.Failed, _ = strconv.Atoi(v)
		case "Total banned":
			j.Total, _ = strconv.Atoi(v)
		case "Banned IP list":
			j.Banned = append(j.Banned, strings.Fields(v)...)
		}
	}
	return j
}

func (a *Agent) applyGuard(ctx context.Context, g wire.Guard, emit func(any) error) error {
	if err := g.Validate(); err != nil {
		return err
	}
	unlock, err := a.lock("/system")
	if err != nil {
		return errors.New("another change to this server is still running")
	}
	defer unlock()
	return timed(emit, "Break-in protection", func(line func(string)) error {
		if !g.On {
			if !exists("/usr/bin/fail2ban-server") {
				return nil
			}
			if !exists(jailConf) {
				return errors.New("fail2ban was set up on this server by hand, so the panel leaves it on")
			}
			if exists(a.file("guard-was-here")) { // it ran before the panel came; put that back
				if err := os.Remove(jailConf); err != nil {
					return err
				}
				_, err := run(ctx, "systemctl", "restart", "fail2ban")
				line("The panel's rules are gone. The ones that were here before stay on.")
				return err
			}
			_, err := run(ctx, "systemctl", "disable", "--now", "fail2ban")
			line("Off. Nobody is blocked any more.")
			return err
		}
		if !exists("/usr/bin/fail2ban-server") || !exists("/usr/sbin/nft") || !exists("/usr/lib/python3/dist-packages/systemd/journal.py") {
			if err := apt(ctx, line, "update"); err != nil {
				return err
			}
			if err := aptInstall(ctx, line, "fail2ban", "nftables", "python3-systemd"); err != nil {
				return err
			}
		}
		if active(ctx, "fail2ban") && !exists(jailConf) {
			if err := writeAtomic(a.file("guard-was-here"), nil, 0o600, 0, 0); err != nil {
				return err
			}
		}
		b, _ := json.Marshal(g)
		if err := errors.Join(
			writeAtomic(a.guardFile(), b, 0o600, 0, 0),
			writeAtomic("/etc/fail2ban/action.d/iwos-nginx.conf", []byte(nginxAction), 0o644, 0, 0),
			writeAtomic("/etc/fail2ban/filter.d/iwos-web.conf", []byte(webFilter), 0o644, 0, 0),
			writeAtomic("/etc/fail2ban/filter.d/iwos-scan.conf", []byte(scanFilter), 0o644, 0, 0)); err != nil {
			return err
		}
		text, skipped := guardConf(g, sshPorts(sshd(ctx)), exists("/usr/sbin/nginx"), exists(dovecotConf))
		if exists("/usr/sbin/nginx") {
			if err := prepareWebJails(); err != nil {
				return err
			}
		}
		if slices.Contains(g.Jails, "repeat") && !exists("/var/log/fail2ban.log") {
			if err := os.WriteFile("/var/log/fail2ban.log", nil, 0o640); err != nil {
				return err
			}
		}
		if err := changeFiles(map[string]fileChange{jailConf: {[]byte(text), 0o644}}, func() error {
			if _, err := run(ctx, "fail2ban-client", "-t"); err != nil {
				return err
			}
			_, err1 := run(ctx, "systemctl", "enable", "fail2ban")
			_, err2 := run(ctx, "systemctl", "restart", "fail2ban")
			if err := errors.Join(err1, err2); err != nil {
				return err
			}
			for range 40 { // it opens its socket a little after starting
				if _, err = run(ctx, "fail2ban-client", "ping"); err == nil {
					return nil
				}
				time.Sleep(250 * time.Millisecond)
			}
			return err
		}); err != nil {
			return err
		}
		for _, s := range skipped {
			line(s)
		}
		line(fmt.Sprintf("On. %d failures in %d minutes block an address for %d minutes.", g.MaxRetry, g.FindMins, g.BanMins))
		return nil
	})
}

// refreshGuard turns jails on or off after a web or mail server appears.
func (a *Agent) refreshGuard(ctx context.Context) {
	if !exists(jailConf) || !active(ctx, "fail2ban") {
		return
	}
	var g wire.Guard
	if json.Unmarshal([]byte(readFile(a.guardFile())), &g) != nil || g.Validate() != nil {
		return
	}
	text, _ := guardConf(g, sshPorts(sshd(ctx)), exists("/usr/sbin/nginx"), exists(dovecotConf))
	if exists("/usr/sbin/nginx") {
		_ = prepareWebJails()
	}
	if text != readFile(jailConf) {
		_ = writeAtomic(jailConf, []byte(text), 0o644, 0, 0)
	}
	_, _ = run(ctx, "fail2ban-client", "reload") // also finds the logs of new sites
}

// fail2ban refuses to start a jail without at least one log file.
func prepareWebJails() error {
	if err := os.MkdirAll(nginxDir, 0o755); err != nil {
		return err
	}
	for _, f := range []string{"/var/log/nginx/iwos-default.access.log", nginxDir + "/banned-iwos-web.conf", nginxDir + "/banned-iwos-scan.conf"} {
		h, err := os.OpenFile(f, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		h.Close()
	}
	return writeAtomic(filepath.Join(nginxConf, "iwos-common.conf"), []byte(nginxCommon), 0o644, 0, 0)
}

func guardConf(g wire.Guard, ssh []int, web, mail bool) (string, []string) {
	var b strings.Builder
	var skipped []string
	fmt.Fprintf(&b, "# Managed by iwos-agent. Changes here are overwritten.\n[DEFAULT]\nbanaction = nftables[type=multiport]\nbanaction_allports = nftables[type=allports]\nmaxretry = %d\nfindtime = %dm\nbantime = %dm\nignoreip = 127.0.0.1/8 ::1 %s\n",
		g.MaxRetry, g.FindMins, g.BanMins, strings.Join(g.Ignore, " "))
	on := func(j string) bool { return slices.Contains(g.Jails, j) }
	fmt.Fprintf(&b, "\n[sshd]\nenabled = %t\nbackend = systemd\nport = %s\n", on("ssh"), strings.Trim(strings.ReplaceAll(fmt.Sprint(ssh), " ", ","), "[]"))
	for _, j := range []string{"web", "scan"} {
		if on(j) && web {
			fmt.Fprintf(&b, "\n[iwos-%[1]s]\nenabled = true\nbackend = auto\nport = http,https\nlogpath = /var/log/nginx/iwos-*.access.log\nfilter = iwos-%[1]s\naction = iwos-nginx[name=iwos-%[1]s]\n", j)
		} else if on(j) && j == "web" {
			skipped = append(skipped, "Web logins and scanners will be watched once Nginx is installed")
		}
	}
	if on("mail") && mail {
		b.WriteString("\n[postfix]\nenabled = true\nbackend = systemd\nmode = aggressive\n\n[postfix-sasl]\nenabled = true\nbackend = systemd\n\n[dovecot]\nenabled = true\nbackend = systemd\n")
	} else if on("mail") {
		skipped = append(skipped, "Mail logins will be watched once this is a mail server")
	}
	if on("repeat") {
		b.WriteString("\n[recidive]\nenabled = true\nbackend = auto\nlogpath = /var/log/fail2ban.log\nbanaction = %(banaction_allports)s\nbantime = 1w\nfindtime = 1d\n")
	}
	return b.String(), skipped
}

func (a *Agent) ban(ctx context.Context, b wire.GuardBan) error {
	if !wire.ValidIP(b.IP) {
		return errors.New("that isn't an IP address")
	}
	out, err := run(ctx, "fail2ban-client", "status")
	if err != nil {
		return err
	}
	_, names, _ := strings.Cut(out, "Jail list:")
	if l := jailNames[b.Jail]; l != nil {
		b.Jail = l[0]
	}
	known := false
	for n := range strings.SplitSeq(strings.TrimSpace(names), ",") {
		known = known || strings.TrimSpace(n) == b.Jail
	}
	if !known {
		return fmt.Errorf("nothing called %q is being watched", b.Jail)
	}
	act := "unbanip"
	if b.Ban {
		act = "banip"
	}
	_, err = run(ctx, "fail2ban-client", "set", b.Jail, act, b.IP)
	return err
}
