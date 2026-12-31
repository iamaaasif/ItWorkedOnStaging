package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// survey looks at what a server already runs. It must stay read-only: it opens
// config files and /proc, and runs only programs that print state.
func (a *Agent) survey(ctx context.Context) *wire.Survey {
	s := &wire.Survey{At: time.Now().UTC(), Web: []string{}, Sites: []wire.FoundSite{}, Apps: []wire.FoundApp{},
		Databases: []wire.FoundDB{}, Ports: []wire.OpenPort{}, Notes: []string{}}
	for _, p := range [][2]string{{"/usr/local/CyberCP", "CyberPanel"}, {"/usr/local/psa", "Plesk"}, {"/usr/local/cpanel", "cPanel"}, {"/usr/local/hestia", "Hestia"}, {"/etc/runcloud", "RunCloud"}, {"/usr/local/directadmin", "DirectAdmin"}} {
		if exists(p[0]) {
			s.Panel = p[1]
			break
		}
	}
	listen := listeners(ctx)
	byProg := func(names ...string) bool {
		return slices.ContainsFunc(listen, func(l listener) bool { return slices.Contains(names, l.prog) })
	}
	if exists("/usr/local/lsws/conf") {
		s.Web = append(s.Web, "OpenLiteSpeed")
		s.Sites = append(s.Sites, litespeedSites("/usr/local/lsws")...)
	}
	if exists("/usr/sbin/nginx") {
		if conf, err := run(ctx, "nginx", "-T"); err == nil || conf != "" {
			found := nginxSites(conf)
			if len(found) > 0 || byProg("nginx") {
				s.Web = append(s.Web, "Nginx")
			}
			s.Sites = append(s.Sites, found...)
		}
	}
	if exists("/etc/apache2/sites-enabled") && byProg("apache2") {
		s.Web = append(s.Web, "Apache")
		s.Sites = append(s.Sites, apacheSites("/etc/apache2/sites-enabled")...)
	}
	caddy, caddyErr := findCaddy(ctx)
	if caddy != nil {
		s.Web = append(s.Web, "Caddy")
		if conf, err := caddy.conf(ctx); err != nil {
			s.Notes = append(s.Notes, sentence(err))
		} else {
			s.Sites = append(s.Sites, conf.sites(caddy.file)...)
		}
		if l, _ := filepath.Glob(caddyDir + "/site-*.caddy"); len(l) > 0 && !hasImport(readFile(caddy.file)) {
			s.Notes = append(s.Notes, "The line that reads the panel's sites is gone from "+caddy.file+", so their domains may not work. The next deploy or change to a domain puts it back; to do it now, press Edit on one of them under Domains and save.")
		}
	}
	for i := range s.Sites {
		x := &s.Sites[i]
		if x.Aliases == nil {
			x.Aliases = []string{}
		}
		x.WordPress = wordPressVersion(x.Root)
		if i < 200 {
			x.CertUntil = certUntil(x.Host)
		}
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Host < s.Sites[j].Host })

	procs := processes()
	s.Apps = append(append(append(s.Apps, pm2Apps(procs, listen)...), unitApps(ctx, procs, listen)...), dockerApps(ctx)...)
	ours := map[string]bool{}
	es, _ := os.ReadDir(a.AppsDir)
	for _, e := range es {
		if st, err := a.loadState(e.Name()); err == nil {
			for _, d := range st.DBs {
				ours[d] = true
			}
		}
	}
	s.Databases = append(slices.DeleteFunc(mysqlDirs("/var/lib/mysql"), func(d wire.FoundDB) bool { return ours[d.Name] }), postgresDBs(ctx)...)
	for _, p := range hostPlaces(ctx) { // its names need a login
		if p.engine == "mongo" {
			s.Databases = append(s.Databases, wire.FoundDB{Engine: "mongo", Name: p.service, Bytes: dirSize("/var/lib/mongodb")})
		}
	}
	if m := a.foundMail(ctx); m != nil {
		s.Mail = m
	}
	switch {
	case exists("/usr/sbin/csf"):
		s.Firewall = "CSF"
	case active(ctx, "firewalld"):
		s.Firewall = "firewalld"
	case exists("/usr/sbin/ufw"):
		if out, _ := run(ctx, "ufw", "status"); strings.Contains(out, "Status: active") {
			s.Firewall = "ufw"
		}
	}
	for _, l := range listen {
		if l.public && !slices.ContainsFunc(s.Ports, func(p wire.OpenPort) bool { return p.Port == l.port }) {
			s.Ports = append(s.Ports, wire.OpenPort{Port: l.port, Program: l.prog})
		}
	}
	sort.Slice(s.Ports, func(i, j int) bool { return s.Ports[i].Port < s.Ports[j].Port })

	if caddy != nil {
		s.Notes = append(s.Notes, "Caddy serves the web here, and stays in charge of it. Once changes are allowed, the panel can send domains through it to Node.js apps, Docker apps and other local ports. It adds one line to "+caddy.file+" for its own sites and leaves the rest as it is. WordPress, PHP and static sites need a server with Nginx.")
	} else if caddyErr != nil {
		s.Notes = append(s.Notes, sentence(caddyErr))
	} else if w := otherWeb(listen); w != "" {
		s.Notes = append(s.Notes, w+" already serves the web here, so the panel can't publish sites of its own on this server. Node apps can still run on a local port.")
	}
	if s.Mail != nil {
		s.Notes = append(s.Notes, "The mail server here wasn't set up by the panel. It is shown, and never changed.")
	}
	if s.Firewall == "CSF" || s.Firewall == "firewalld" {
		s.Notes = append(s.Notes, "The firewall here is "+s.Firewall+". The panel only manages ufw, so it leaves this one alone.")
	}
	if !supported() {
		s.Notes = append(s.Notes, "The panel can only change servers with Ubuntu 22.04 or 24.04, so this one can only be watched.")
	}
	return s
}

func sentence(err error) string {
	m := err.Error()
	return strings.ToUpper(m[:1]) + m[1:] + "."
}

// existing reports whether a server runs something worth protecting.
func existing(s *wire.Survey) bool {
	return s.Panel != "" || len(s.Sites) > 0 || len(s.Apps) > 0 || len(s.Databases) > 0 || s.Mail != nil || s.Firewall == "CSF" || s.Firewall == "firewalld" || !supported()
}

func supported() bool {
	r := readFile("/etc/os-release")
	return strings.Contains(r, "\nID=ubuntu") && (strings.Contains(r, `VERSION_ID="22.04"`) || strings.Contains(r, `VERSION_ID="24.04"`))
}

func (a *Agent) mode() string {
	if strings.TrimSpace(readFile(a.file("mode"))) == wire.ModeWatch {
		return wire.ModeWatch
	}
	return wire.ModeManage
}

func (a *Agent) setMode(m string) error {
	switch m {
	case wire.ModeManage:
		if !supported() {
			return errors.New("the panel can only change servers with Ubuntu 22.04 or 24.04, so this one can only be watched")
		}
	case wire.ModeWatch:
	default:
		return errors.New("pick watch or manage")
	}
	return writeAtomic(a.file("mode"), []byte(m+"\n"), 0o600, 0, 0)
}

// --- listening ports

type listener struct {
	port   int
	public bool
	prog   string
	pid    int
}

var ssUser = regexp.MustCompile(`\(\("([^"]+)",pid=([0-9]+)`)

func listeners(ctx context.Context) []listener {
	out, err := run(ctx, "ss", "-H", "-ltnp")
	if err != nil {
		return nil
	}
	return parseSS(out)
}

func parseSS(out string) []listener {
	var ls []listener
	for l := range strings.Lines(out) {
		f := strings.Fields(l)
		if len(f) < 5 {
			continue
		}
		i := strings.LastIndex(f[3], ":")
		if i < 0 {
			continue
		}
		port, err := strconv.Atoi(f[3][i+1:])
		if err != nil {
			continue
		}
		host, _, _ := strings.Cut(strings.Trim(f[3][:i], "[]"), "%")
		ip := net.ParseIP(host)
		x := listener{port: port, public: host == "*" || ip != nil && !ip.IsLoopback()}
		if m := ssUser.FindStringSubmatch(l); m != nil {
			x.prog = m[1]
			x.pid, _ = strconv.Atoi(m[2])
		}
		ls = append(ls, x)
	}
	return ls
}

// otherWeb names a web server that isn't nginx and holds the web ports.
func otherWeb(ls []listener) string {
	for _, l := range ls {
		if l.port != 80 && l.port != 443 {
			continue
		}
		switch {
		case l.prog == "nginx" || l.prog == "":
		case strings.HasPrefix(l.prog, "litespeed") || strings.HasPrefix(l.prog, "openlitespeed") || strings.HasPrefix(l.prog, "lshttpd"):
			return "OpenLiteSpeed"
		case l.prog == "apache2" || l.prog == "httpd":
			return "Apache"
		default:
			return l.prog
		}
	}
	return ""
}

// --- sites

func splitHosts(s string) []string {
	var out []string
	for h := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if h = strings.ToLower(strings.TrimSpace(h)); wire.ValidHost(h) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

var lsPHP = regexp.MustCompile(`lsphp([0-9])([0-9]+)`)

func litespeedSites(root string) []wire.FoundSite {
	var out []wire.FoundSite
	main := readFile(filepath.Join(root, "conf/httpd_config.conf"))
	hosts, homes := map[string][]string{}, map[string]string{}
	vh := ""
	for l := range strings.Lines(main) {
		f := strings.Fields(l)
		switch {
		case len(f) >= 3 && f[0] == "map": // in a listener: map <vhost> <domains>
			for _, h := range splitHosts(strings.Join(f[2:], " ")) {
				if !slices.Contains(hosts[f[1]], h) {
					hosts[f[1]] = append(hosts[f[1]], h)
				}
			}
		case len(f) >= 2 && strings.EqualFold(f[0], "virtualhost"):
			vh = strings.TrimSuffix(f[1], "{")
		case len(f) == 2 && f[0] == "vhRoot" && vh != "":
			homes[vh] = f[1]
		}
	}
	files, _ := filepath.Glob(filepath.Join(root, "conf/vhosts/*/vhost.conf"))
	for _, file := range files {
		name := filepath.Base(filepath.Dir(file))
		if name == "Example" {
			continue
		}
		x := wire.FoundSite{Server: "OpenLiteSpeed", Config: file}
		names := append([]string{}, hosts[name]...)
		home := strings.ReplaceAll(homes[name], "$VH_NAME", name)
		if home == "" {
			home = "/home/" + name
		}
		text := readFile(file)
		for l := range strings.Lines(text) {
			f := strings.Fields(l)
			if len(f) < 2 {
				continue
			}
			switch f[0] {
			case "docRoot":
				if x.Root == "" {
					x.Root = strings.TrimSuffix(strings.NewReplacer("$VH_ROOT", home, "$VH_NAME", name).Replace(f[1]), "/")
				}
			case "vhDomain", "vhAliases":
				names = append(names, splitHosts(strings.ReplaceAll(strings.Join(f[1:], " "), "$VH_NAME", name))...)
			}
		}
		if m := lsPHP.FindStringSubmatch(text); m != nil {
			x.PHP = m[1] + "." + m[2]
		}
		if len(names) == 0 {
			names = splitHosts(name)
		}
		if len(names) == 0 {
			continue
		}
		// The folder is named after the main domain in CyberPanel.
		if i := slices.Index(names, strings.ToLower(name)); i > 0 {
			names[0], names[i] = names[i], names[0]
		}
		x.Host = names[0]
		for _, h := range names[1:] {
			if h != x.Host && !slices.Contains(x.Aliases, h) {
				x.Aliases = append(x.Aliases, h)
			}
		}
		out = append(out, x)
	}
	return out
}

// ngToken splits an nginx config into words and the signs { } ;.
var ngToken = regexp.MustCompile(`(?s)"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|#[^\n]*|[{};]|(?:\\.|\$\{|[^\s{};"'\\])(?:\\.|\$\{[^}]*\}|[^\s{};\\])*`)

// nginxSites reads what "nginx -T" prints. The panel's own files are left out.
func nginxSites(conf string) []wire.FoundSite {
	type block struct {
		file string
		site wire.FoundSite
	}
	var out []wire.FoundSite
	upstreams := map[string]string{}
	for _, part := range strings.Split(conf, "# configuration file ")[min(1, strings.Count(conf, "# configuration file ")):] {
		file, text, _ := strings.Cut(part, ":\n")
		if strings.Contains(file, "/iwos-") || strings.Contains(file, "/iwos/") {
			continue
		}
		var stack []string
		var words []string
		var cur *block
		up := ""
		for _, t := range ngToken.FindAllString(text, -1) {
			if t[0] == '#' {
				continue
			}
			switch t {
			case "{":
				name := ""
				if len(words) > 0 {
					name = words[0]
				}
				stack = append(stack, name)
				if name == "server" && len(stack) > 0 {
					cur = &block{file: file}
				}
				if name == "upstream" && len(words) > 1 {
					up = words[1]
				}
				words = nil
			case "}":
				if len(stack) > 0 {
					if stack[len(stack)-1] == "server" && cur != nil {
						if cur.site.Host != "" {
							cur.site.Server, cur.site.Config = "Nginx", file
							out = append(out, cur.site)
						}
						cur = nil
					}
					if stack[len(stack)-1] == "upstream" {
						up = ""
					}
					stack = stack[:len(stack)-1]
				}
				words = nil
			case ";":
				if len(words) >= 2 {
					v := strings.Trim(words[1], `"'`)
					switch {
					case up != "" && words[0] == "server":
						if upstreams[up] == "" {
							upstreams[up] = v
						}
					case cur == nil:
					case words[0] == "server_name":
						for _, h := range splitHosts(strings.Join(words[1:], " ")) {
							if cur.site.Host == "" {
								cur.site.Host = h
							} else {
								cur.site.Aliases = append(cur.site.Aliases, h)
							}
						}
					case words[0] == "root" && cur.site.Root == "":
						cur.site.Root = strings.TrimSuffix(v, "/")
					case words[0] == "proxy_pass" && cur.site.Proxy == "":
						cur.site.Proxy = v
					case words[0] == "fastcgi_pass" && cur.site.PHP == "":
						cur.site.PHP = "yes"
						if m := regexp.MustCompile(`php([0-9]\.[0-9])`).FindStringSubmatch(v); m != nil {
							cur.site.PHP = m[1]
						}
					}
				}
				words = nil
			default:
				words = append(words, t)
			}
		}
	}
	// One site is usually two blocks: a redirect on port 80 and the real one.
	var merged []wire.FoundSite
	for _, s := range out {
		if u, err := url.Parse(s.Proxy); err == nil && upstreams[u.Host] != "" {
			s.Proxy = u.Scheme + "://" + upstreams[u.Host]
		}
		i := slices.IndexFunc(merged, func(m wire.FoundSite) bool { return m.Host == s.Host || slices.Contains(m.Aliases, s.Host) })
		if i < 0 {
			merged = append(merged, s)
			continue
		}
		m := &merged[i]
		m.Root, m.Proxy, m.PHP = first(m.Root, s.Root), first(m.Proxy, s.Proxy), first(m.PHP, s.PHP)
		for _, h := range s.Aliases {
			if h != m.Host && !slices.Contains(m.Aliases, h) {
				m.Aliases = append(m.Aliases, h)
			}
		}
	}
	return merged
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func apacheSites(dir string) []wire.FoundSite {
	var out []wire.FoundSite
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, file := range files {
		var cur *wire.FoundSite
		for l := range strings.Lines(readFile(file)) {
			f := strings.Fields(l)
			if len(f) == 0 {
				continue
			}
			arg := strings.Trim(strings.Join(f[1:], " "), `"`)
			switch strings.ToLower(f[0]) {
			case "<virtualhost":
				cur = &wire.FoundSite{Server: "Apache", Config: file}
			case "</virtualhost>":
				if cur != nil && cur.Host != "" && !slices.ContainsFunc(out, func(x wire.FoundSite) bool { return x.Host == cur.Host }) {
					out = append(out, *cur)
				}
				cur = nil
			case "servername":
				if h := splitHosts(strings.SplitN(arg, ":", 2)[0]); cur != nil && len(h) > 0 {
					cur.Host = h[0]
				}
			case "serveralias":
				if cur != nil {
					cur.Aliases = append(cur.Aliases, splitHosts(arg)...)
				}
			case "documentroot":
				if cur != nil {
					cur.Root = arg
				}
			case "proxypass":
				if cur != nil && len(f) > 2 {
					cur.Proxy = f[2]
				}
			}
		}
	}
	return out
}

var wpVersion = regexp.MustCompile(`\$wp_version\s*=\s*'([^']{1,20})'`)

func wordPressVersion(root string) string {
	if root == "" {
		return ""
	}
	if m := wpVersion.FindStringSubmatch(readFile(filepath.Join(root, "wp-includes/version.php"))); m != nil {
		return m[1]
	}
	return ""
}

// certUntil asks the server's own port 443 which certificate it shows.
func certUntil(host string) int64 {
	d := &net.Dialer{Timeout: time.Second}
	c, err := tls.DialWithDialer(d, "tcp", "127.0.0.1:443", &tls.Config{ServerName: strings.Replace(host, "*", "www", 1), InsecureSkipVerify: true}) // only its date is read
	if err != nil {
		return 0
	}
	defer c.Close()
	leaf := c.ConnectionState().PeerCertificates[0]
	if leaf.VerifyHostname(strings.Replace(host, "*", "www", 1)) != nil {
		return 0
	}
	return leaf.NotAfter.Unix()
}

// --- apps

type proc struct {
	pid, parent int
	args        []string
	rss         uint64
}

func processes() map[int]proc {
	out := map[int]proc{}
	es, _ := os.ReadDir("/proc")
	page := uint64(os.Getpagesize())
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat := readFile("/proc/" + e.Name() + "/stat")
		_, rest, ok := strings.Cut(stat[max(0, strings.LastIndex(stat, ")")):], ") ")
		f := strings.Fields(rest)
		if !ok || len(f) < 22 {
			continue
		}
		p := proc{pid: pid, args: strings.Split(strings.TrimRight(readFile("/proc/"+e.Name()+"/cmdline"), "\x00"), "\x00")}
		p.parent, _ = strconv.Atoi(f[1])
		n, _ := strconv.ParseUint(f[21], 10, 64)
		p.rss = n * page
		out[pid] = p
	}
	return out
}

// family is a process and everything it started.
func family(ps map[int]proc, pid int) []int {
	out := []int{pid}
	for i := 0; i < len(out); i++ {
		for _, p := range ps {
			if p.parent == out[i] && !slices.Contains(out, p.pid) {
				out = append(out, p.pid)
			}
		}
	}
	return out
}

func (x *foundProc) measure(ps map[int]proc, ls []listener, pid int) {
	x.Ports = []int{}
	for _, id := range family(ps, pid) {
		x.Memory += ps[id].rss
		for _, l := range ls {
			if l.pid == id && !slices.Contains(x.Ports, l.port) {
				x.Ports = append(x.Ports, l.port)
			}
		}
	}
	x.User = owner(pid)
}

type foundProc struct{ wire.FoundApp }

func owner(pid int) string {
	for l := range strings.Lines(readFile("/proc/" + strconv.Itoa(pid) + "/status")) {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "Uid:" {
			for u := range strings.Lines(readFile("/etc/passwd")) {
				if p := strings.Split(u, ":"); len(p) > 2 && p[2] == f[1] {
					return p[0]
				}
			}
			return f[1]
		}
	}
	return ""
}

// gitOf finds the repository a folder was cloned from, without any login that
// may be written in its address.
func gitOf(dir string) (repo, branch string) {
	if dir == "" {
		return "", ""
	}
	git := gitDir(dir)
	if git == "" {
		return "", ""
	}
	in := false
	for l := range strings.Lines(readFile(filepath.Join(git, "config"))) {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			in = l == `[remote "origin"]`
		} else if k, v, ok := strings.Cut(l, "="); in && ok && strings.TrimSpace(k) == "url" {
			repo = strings.TrimSpace(v)
			if u, err := url.Parse(repo); err == nil && u.User != nil && u.Scheme != "ssh" {
				u.User = nil
				repo = u.String()
			}
		}
	}
	branch, _ = strings.CutPrefix(strings.TrimSpace(readFile(filepath.Join(git, "HEAD"))), "ref: refs/heads/")
	if repo == "" {
		branch = ""
	}
	return
}

// pm2Apps finds them through /proc. Running pm2 itself could start its daemon.
func pm2Apps(ps map[int]proc, ls []listener) []wire.FoundApp {
	var out []wire.FoundApp
	for _, god := range ps {
		if len(god.args) == 0 || !strings.HasPrefix(god.args[0], "PM2 v") {
			continue
		}
		for _, p := range ps {
			if p.parent != god.pid {
				continue
			}
			env := map[string]string{}
			for kv := range strings.SplitSeq(readFile("/proc/"+strconv.Itoa(p.pid)+"/environ"), "\x00") {
				if k, v, ok := strings.Cut(kv, "="); ok && (k == "name" || k == "pm_cwd" || k == "pm_exec_path") { // nothing else leaves this function
					env[k] = v
				}
			}
			if env["name"] == "" {
				continue
			}
			x := foundProc{wire.FoundApp{Name: env["name"], Runner: "pm2", Dir: env["pm_cwd"], Start: env["pm_exec_path"], State: "running"}}
			x.measure(ps, ls, p.pid)
			x.Repo, x.Branch = gitOf(x.Dir)
			out = append(out, x.FoundApp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Services that hosting software puts next to people's own.
var notApps = regexp.MustCompile(`^(iwos-.*|snap[.-].*|dbus-.*|lscpd|lsws|lshttpd|lsmcd|cyberpanel.*|csf|lfd|redis|mysql|mysqld|mariadb|sshd?|syslog|do-agent|droplet-agent|cloud-.*|multipathd|vmtoolsd|iscsi|pm2-.*|gunicorn.*cyberpanel.*)$`)

func unitApps(ctx context.Context, ps map[int]proc, ls []listener) []wire.FoundApp {
	var out []wire.FoundApp
	es, _ := os.ReadDir("/etc/systemd/system")
	for _, e := range es {
		name, ok := strings.CutSuffix(e.Name(), ".service")
		if !ok || !e.Type().IsRegular() || strings.HasSuffix(name, "@") || notApps.MatchString(name) {
			continue
		}
		p, err := show(ctx, e.Name(), "ActiveState", "MainPID", "WorkingDirectory", "User", "Type")
		if err != nil || p["Type"] == "oneshot" {
			continue
		}
		x := foundProc{wire.FoundApp{Name: name, Runner: "systemd", Dir: strings.TrimPrefix(p["WorkingDirectory"], "!"), State: p["ActiveState"], Ports: []int{}}}
		if x.State == "active" {
			x.State = "running"
		}
		if pid, _ := strconv.Atoi(p["MainPID"]); pid > 0 {
			x.measure(ps, ls, pid)
			x.Start = strings.Join(ps[pid].args[:min(2, len(ps[pid].args))], " ") // later arguments may hold secrets
		}
		x.User = first(x.User, p["User"])
		x.Repo, x.Branch = gitOf(x.Dir)
		out = append(out, x.FoundApp)
	}
	return out
}

func dockerApps(ctx context.Context) []wire.FoundApp {
	if !exists("/var/run/docker.sock") {
		return nil
	}
	text, err := run(ctx, "docker", "ps", "-a", "--format", "{{json .}}")
	if err != nil {
		return nil
	}
	var out []wire.FoundApp
	for l := range strings.Lines(text) {
		var c struct{ Names, Image, State, Ports string }
		if json.Unmarshal([]byte(l), &c) != nil {
			continue
		}
		x := wire.FoundApp{Name: c.Names, Runner: "docker", Start: c.Image, State: c.State, Ports: []int{}}
		for _, m := range regexp.MustCompile(`:([0-9]+)->`).FindAllStringSubmatch(c.Ports, -1) {
			if n, _ := strconv.Atoi(m[1]); !slices.Contains(x.Ports, n) {
				x.Ports = append(x.Ports, n)
			}
		}
		out = append(out, x)
	}
	return out
}

// --- databases and mail

// mysqlDirs reads database names off the disk, which needs no login.
func mysqlDirs(dir string) []wire.FoundDB {
	out := []wire.FoundDB{}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		n := e.Name()
		if !e.IsDir() || n == "mysql" || n == "sys" || n == "performance_schema" || n == "information_schema" || strings.HasPrefix(n, "#") || strings.HasPrefix(n, ".") || n == "lost+found" {
			continue
		}
		out = append(out, wire.FoundDB{Engine: "mysql", Name: unescapeDB(n), Bytes: dirSize(filepath.Join(dir, n))})
	}
	return out
}

// unescapeDB turns MySQL's folder names back: my@002dblog is my-blog.
func unescapeDB(n string) string {
	return regexp.MustCompile(`@[0-9a-f]{4}`).ReplaceAllStringFunc(n, func(s string) string {
		c, err := strconv.ParseUint(s[1:], 16, 32)
		if err != nil {
			return s
		}
		return string(rune(c))
	})
}

func dirSize(dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if in, err := d.Info(); err == nil {
				n += in.Size()
			}
		}
		return nil
	})
	return
}

func postgresDBs(ctx context.Context) []wire.FoundDB {
	if !active(ctx, "postgresql") {
		return nil
	}
	text, err := run(ctx, "runuser", "-u", "postgres", "--", "psql", "-AtqX", "-F", "\t", "-c", "SELECT datname, pg_database_size(datname) FROM pg_database WHERE NOT datistemplate AND datname<>'postgres'")
	if err != nil {
		return nil
	}
	var out []wire.FoundDB
	for l := range strings.Lines(text) {
		if n, b, ok := strings.Cut(strings.TrimSpace(l), "\t"); ok {
			size, _ := strconv.ParseInt(b, 10, 64)
			out = append(out, wire.FoundDB{Engine: "pg", Name: n, Bytes: size})
		}
	}
	return out
}

func (a *Agent) foundMail(ctx context.Context) *wire.FoundMail {
	if strings.HasPrefix(readFile(postfixConf), mailMark) {
		return nil
	}
	m := &wire.FoundMail{Software: []string{}, Domains: []string{}}
	for _, s := range []string{"postfix", "exim4", "dovecot", "opendkim", "rspamd", "spamassassin"} {
		if active(ctx, s) {
			m.Software = append(m.Software, s)
		}
	}
	if !slices.Contains(m.Software, "postfix") && !slices.Contains(m.Software, "exim4") && !slices.Contains(m.Software, "dovecot") {
		return nil
	}
	ds, _ := os.ReadDir("/home/vmail") // where CyberPanel keeps mailboxes
	for _, d := range ds {
		if !d.IsDir() || !wire.ValidHost(d.Name()) {
			continue
		}
		m.Domains = append(m.Domains, d.Name())
		us, _ := os.ReadDir(filepath.Join("/home/vmail", d.Name()))
		for _, u := range us {
			if u.IsDir() {
				m.Boxes++
			}
		}
	}
	return m
}
