package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// A server that had Caddy before the panel keeps it. The panel's sites are
// files of their own, and the Caddyfile gets one line that reads them.
const (
	caddyDir    = "/etc/caddy/iwos"
	caddyImport = "import " + caddyDir + "/site-*.caddy"
	caddyNote   = "# Sites from the ItWorkedOnStaging panel. It adds and removes the line below."
)

// caddyServer is the running Caddy that holds the web ports.
type caddyServer struct {
	file string // the Caddyfile
	gid  int    // the group that Caddy reads its files as
	user string
	env  []string
	bin  string
}

// findCaddy returns nil if Caddy doesn't serve the web here, and an error if it
// does in a way the panel can't add to.
func findCaddy(ctx context.Context) (*caddyServer, error) {
	pid, taken := 0, false
	for _, l := range listeners(ctx) {
		if l.port == 80 || l.port == 443 {
			taken = true
			if l.prog == "caddy" {
				pid = l.pid
			}
		}
	}
	unit, err := show(ctx, "caddy", "MainPID", "ActiveState", "UnitFileState", "CanReload")
	if err != nil {
		return nil, err
	}
	if pid == 0 {
		if !taken && unit["ActiveState"] != "active" && unit["UnitFileState"] == "enabled" {
			return nil, errors.New("Caddy is set up on this server but isn't running; start it first")
		}
		return nil, nil
	}
	if unit["MainPID"] != strconv.Itoa(pid) {
		return nil, errors.New("the Caddy on this server runs in a container or was started by hand. The panel can only add sites to one that runs as the service caddy")
	}
	proc := fmt.Sprintf("/proc/%d", pid)
	c := &caddyServer{file: "/etc/caddy/Caddyfile", env: strings.Split(strings.TrimRight(readFile(proc+"/environ"), "\x00"), "\x00")}
	c.env = slices.DeleteFunc(c.env, func(v string) bool { return strings.HasPrefix(v, "NOTIFY_SOCKET=") })
	_, c.gid, c.user, _ = ownerOf(proc)
	if c.bin, err = os.Readlink(proc + "/exe"); err != nil {
		return nil, err
	}
	args := strings.Split(strings.TrimRight(readFile(proc+"/cmdline"), "\x00"), "\x00")
	adapter := "caddyfile"
	for i, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok && i+1 < len(args) {
			v = args[i+1]
		}
		switch strings.TrimLeft(k, "-") {
		case "config", "c":
			c.file = v
		case "adapter", "a":
			adapter = v
		case "resume":
			adapter = ""
		}
	}
	if real, err := filepath.EvalSymlinks(c.file); err == nil {
		c.file = real
	}
	if adapter != "caddyfile" || strings.HasSuffix(c.file, ".json") || !filepath.IsAbs(c.file) || !exists(c.file) || unit["CanReload"] != "yes" {
		return nil, errors.New("the Caddy on this server isn't set up with a Caddyfile, so the panel can't add sites to it")
	}
	return c, nil
}

// caddyConf is what the panel wants to know of Caddy's own form of a config.
type caddyConf struct {
	Apps struct {
		HTTP struct {
			Servers map[string]struct {
				Routes []caddyRoute
				Auto   struct {
					Disable bool
					NoCerts bool `json:"disable_certificates"`
				} `json:"automatic_https"`
			}
		}
	}
}

type caddyRoute struct {
	Match  []struct{ Host []string }
	Handle []struct {
		Handler   string
		Root      string
		Routes    []caddyRoute
		Upstreams []struct{ Dial string }
		Transport struct{ Protocol string }
	}
}

// conf reads the Caddyfile through Caddy, which changes nothing.
func (c *caddyServer) conf(ctx context.Context) (*caddyConf, error) {
	out, err := c.run(ctx, "adapt")
	if err != nil {
		return nil, fmt.Errorf("Caddy can't read its own Caddyfile: %w", err)
	}
	var conf caddyConf
	return &conf, json.Unmarshal(out, &conf)
}

// run has another Caddy do something with the Caddyfile, as the user and with
// the variables of the one that serves the web.
func (c *caddyServer) run(ctx context.Context, what string, args ...string) ([]byte, error) {
	args = append([]string{"-u", c.user, "--", c.bin, what, "--config", c.file, "--adapter", "caddyfile"}, args...)
	cmd := exec.CommandContext(ctx, "runuser", args...)
	cmd.Env, cmd.Dir = c.env, filepath.Dir(c.file)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.New(caddyError(errb.String(), err.Error()))
	}
	return out, nil
}

var caddyErr = regexp.MustCompile(`(?m)^Error: (.*)$`)

func caddyError(out, other string) string {
	if m := caddyErr.FindAllStringSubmatch(out, -1); m != nil {
		return m[len(m)-1][1]
	}
	return other
}

// sites lists what the Caddyfile serves by name, without the panel's own.
func (c *caddyConf) sites(file string) []wire.FoundSite {
	var out []wire.FoundSite
	var look func(x *wire.FoundSite, l []caddyRoute)
	look = func(x *wire.FoundSite, l []caddyRoute) {
		for _, r := range l {
			for _, h := range r.Handle {
				switch {
				case h.Handler == "vars":
					x.Root = first(x.Root, h.Root)
				case h.Handler == "reverse_proxy" && h.Transport.Protocol == "fastcgi":
					x.PHP = first(x.PHP, "yes")
				case h.Handler == "reverse_proxy" && len(h.Upstreams) > 0 && x.Proxy == "":
					x.Proxy = "http://" + h.Upstreams[0].Dial
				}
				look(x, h.Routes)
			}
		}
	}
	names := []string{}
	for n := range c.Apps.HTTP.Servers {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		for _, r := range c.Apps.HTTP.Servers[n].Routes {
			var hosts []string
			for _, m := range r.Match {
				hosts = append(hosts, splitHosts(strings.Join(m.Host, " "))...)
			}
			if len(hosts) == 0 || exists(caddySite(hosts[0])) {
				continue
			}
			x := wire.FoundSite{Host: hosts[0], Aliases: hosts[1:], Server: "Caddy", Config: file}
			look(&x, []caddyRoute{r})
			i := slices.IndexFunc(out, func(o wire.FoundSite) bool { return o.Host == x.Host })
			if i < 0 {
				out = append(out, x)
				continue
			}
			out[i].Root, out[i].Proxy, out[i].PHP = first(out[i].Root, x.Root), first(out[i].Proxy, x.Proxy), first(out[i].PHP, x.PHP)
			for _, h := range x.Aliases {
				if !slices.Contains(out[i].Aliases, h) {
					out[i].Aliases = append(out[i].Aliases, h)
				}
			}
		}
	}
	return out
}

func (c *caddyConf) noCerts() bool {
	for _, s := range c.Apps.HTTP.Servers {
		if s.Auto.Disable || s.Auto.NoCerts {
			return true
		}
	}
	return false
}

func caddySite(host string) string { return caddyDir + "/site-" + siteFile(host) + ".caddy" }
func caddyApp(app string) string   { return caddyDir + "/app-" + app + ".conf" }
func caddyPort(port int) fileChange {
	return fileChange{fmt.Appendf(nil, "to 127.0.0.1:%d\n", port), 0o640}
}
func caddyCerts(host string) []string {
	l, _ := filepath.Glob(caddyDir + "/cert-" + siteFile(host) + "-*")
	return l
}

var caddyTmpl = template.Must(template.New("caddy").Parse(`# Managed by iwos-agent. Changes here are overwritten.
# app: {{.AppName}}
{{if .Cert}}http://{{.Host}} {
	redir https://{host}{uri} 308
}
{{end}}{{.Scheme}}{{.Host}} {
{{if .Cert}}	tls {{.Cert}}.crt {{.Cert}}.key
{{end}}{{if .NoIndex}}	header {
		X-Robots-Tag "noindex, nofollow"
		defer
	}
{{end}}{{if .AuthUser}}	{{.Auth}} {
		{{.AuthUser}} {{.AuthHash}}
	}
{{end}}{{if .Target}}	redir {{.Target}} 301
{{else}}{{if .Ranges}}	@iwos_cloudflare remote_ip {{.Ranges}}
	handle @iwos_cloudflare {
		reverse_proxy {
			{{.To}}
			header_up X-Real-IP {http.request.header.CF-Connecting-IP}
			header_up X-Forwarded-For {http.request.header.CF-Connecting-IP}
		}
	}
{{end}}	handle {
		reverse_proxy {
			{{.To}}
			header_up X-Real-IP {http.request.remote.host}
		}
	}
{{end}}}
`))

// render writes a site. cert is the path of its certificate without the ending;
// without one Caddy gets the certificate itself, if plain is false.
func (c *caddyServer) render(ctx context.Context, s wire.Site, cert string, plain bool) ([]byte, error) {
	v := struct {
		Host, AppName, Scheme, Cert, AuthUser, AuthHash, Auth, Target, Ranges, To string
		NoIndex                                                                   bool
	}{Host: s.Host, AppName: "-", Scheme: "https://", Cert: cert, AuthUser: s.AuthUser, AuthHash: s.AuthHash, Auth: "basicauth", NoIndex: s.NoIndex}
	if cert == "" && plain {
		v.Scheme = "http://"
	}
	if s.Proxied {
		v.Ranges = strings.Join(wire.CloudflareRanges, " ")
	}
	if out, err := run(ctx, c.bin, "version"); err == nil && !versionBelow(out, 2, 8) {
		v.Auth = "basic_auth" // the old name goes away some day
	}
	switch s.Kind {
	case "redirect":
		v.Target = s.Redirect
		if s.KeepPath {
			v.Target = strings.TrimSuffix(s.Redirect, "/") + "{uri}"
		}
	case "port":
		v.To = fmt.Sprintf("to 127.0.0.1:%d", s.Port)
	case "app":
		if !s.App.IsNode() {
			return nil, errCaddyPHP
		}
		v.AppName, v.To = s.App.Name, "import "+caddyApp(s.App.Name)
	}
	var b bytes.Buffer
	err := caddyTmpl.Execute(&b, v)
	return b.Bytes(), err
}

var errCaddyPHP = errors.New("Caddy serves the web on this server. The panel can send domains to Node.js apps, Docker apps and other local ports through it, but not to WordPress, PHP or static sites; those need a server with Nginx")

var reVersion = regexp.MustCompile(`(\d+)\.(\d+)`)

func versionBelow(s string, major, minor int) bool {
	m := reVersion.FindStringSubmatch(s)
	if m == nil {
		return true
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return a < major || a == major && b < minor
}

// apply writes files and has Caddy read them. If it can't use the result, the
// files go back to what they were.
func (c *caddyServer) apply(ctx context.Context, files map[string]fileChange) error {
	left, _ := filepath.Glob(caddyDir + "/site-*.caddy")
	left = slices.DeleteFunc(left, func(f string) bool { ch, ok := files[f]; return ok && ch.data == nil })
	any := len(left) > 0
	for f, ch := range files {
		any = any || ch.data != nil && strings.HasPrefix(f, caddyDir+"/site-")
	}
	in, err := os.Stat(c.file)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(c.file)
	if err != nil {
		return err
	}
	if text := withImport(string(b), any); text != string(b) {
		files[c.file] = fileChange{[]byte(text), in.Mode().Perm()}
	}
	tried := false
	err = changeFilesAs(files, c.gid, func() error {
		// Never let the live one find out: the sites would go on, but after a
		// failed reload Caddy 2.6 leaves systemd waiting, and a restart in that
		// state fails and takes every site down. For the same reason this goes
		// past systemctl, which would wait along.
		if _, err := c.run(ctx, "validate"); err != nil {
			return fmt.Errorf("Caddy rejected the change, so nothing was changed: %w", err)
		}
		tried = true
		if _, err := c.run(ctx, "reload", "--force"); err != nil {
			return fmt.Errorf("Caddy didn't take the change, so it was taken back: %w", err)
		}
		return nil
	})
	if err != nil && tried {
		// Loading what worked before also ends that waiting.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, e := c.run(ctx, "reload", "--force"); e != nil {
			return fmt.Errorf("%w. Loading the settings from before didn't work either: %w", err, e)
		}
	}
	return err
}

// withImport adds the line that reads the panel's sites, or takes it out.
func withImport(text string, want bool) string {
	if has := hasImport(text); has == want {
		return text
	}
	if want {
		return strings.TrimRight(text, "\n") + "\n\n" + caddyNote + "\n" + caddyImport + "\n"
	}
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); t != caddyNote && t != caddyImport {
			out = append(out, l)
		}
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
}

func hasImport(text string) bool {
	for l := range strings.Lines(text) {
		if strings.TrimSpace(l) == caddyImport {
			return true
		}
	}
	return false
}

func (c *caddyServer) applySite(ctx context.Context, a *Agent, s wire.Site) error {
	conf, err := c.conf(ctx)
	if err != nil {
		return err
	}
	for _, f := range conf.sites(c.file) {
		if f.Host == s.Host || slices.Contains(f.Aliases, s.Host) {
			return fmt.Errorf("%s is already set up on this server in %s, which the panel didn't write; remove it there first", s.Host, f.Config)
		}
	}
	if err := errors.Join(os.MkdirAll(caddyDir, 0o750), os.Chown(caddyDir, 0, c.gid)); err != nil {
		return err
	}
	files := map[string]fileChange{}
	for _, f := range caddyCerts(s.Host) {
		files[f] = fileChange{}
	}
	cert := ""
	if s.Cert != "" {
		// The name follows the content, so a renewed one is always read again.
		h := sha256.Sum256([]byte(s.Cert + s.Key))
		cert = caddyDir + "/cert-" + siteFile(s.Host) + "-" + hex.EncodeToString(h[:6])
		files[cert+".crt"], files[cert+".key"] = fileChange{[]byte(s.Cert), 0o640}, fileChange{[]byte(s.Key), 0o640}
	}
	text, err := c.render(ctx, s, cert, conf.noCerts() || strings.HasPrefix(s.Host, "*."))
	if err != nil {
		return err
	}
	files[caddySite(s.Host)] = fileChange{text, 0o640}
	if s.Kind == "app" {
		port := s.App.Port
		if st, err := a.loadState(s.App.Name); err == nil && st.Port != 0 {
			port = st.Port
		}
		files[caddyApp(s.App.Name)] = caddyPort(port)
	}
	return c.apply(ctx, files)
}

// changeCaddy changes the panel's own files, also while Caddy is down. Then it
// reads them when it starts.
func changeCaddy(ctx context.Context, files map[string]fileChange) error {
	c, err := findCaddy(ctx)
	if c != nil {
		return c.apply(ctx, files)
	}
	if unit, e := show(ctx, "caddy", "ActiveState"); e != nil || unit["ActiveState"] == "active" {
		return errors.Join(errors.New("Caddy runs, but not the way it did when the panel added sites to it"), err)
	}
	_, gid, _, _ := ownerOf(caddyDir)
	return changeFilesAs(files, gid, func() error { return nil })
}
