package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/panel"
)

const (
	service  = "iwos-panel"
	confFile = "/etc/default/iwos-panel"
	dataDir  = "/var/lib/iwos-panel"
	localUI  = "127.0.0.1:8080"
)

var domainName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9]$`)

// conf is the settings file. Lines that setup doesn't know stay as they are.
type conf struct{ lines []string }

func readConf(b []byte) *conf {
	c := &conf{}
	for l := range strings.Lines(string(b)) {
		c.lines = append(c.lines, strings.TrimRight(l, "\r\n"))
	}
	return c
}

func (c *conf) find(key string) int {
	return slices.IndexFunc(c.lines, func(l string) bool { return strings.HasPrefix(l, key+"=") })
}

func (c *conf) get(key string) string {
	if i := c.find(key); i >= 0 {
		return strings.Trim(c.lines[i][len(key)+1:], `"'`)
	}
	return ""
}

// set changes a setting; an empty value takes it out.
func (c *conf) set(key, val string) {
	i := c.find(key)
	switch {
	case val == "" && i >= 0:
		c.lines = slices.Delete(c.lines, i, i+1)
	case val == "":
	case i >= 0:
		c.lines[i] = key + "=" + val
	default:
		c.lines = append(c.lines, key+"="+val)
	}
}

func (c *conf) bytes() []byte { return []byte(strings.Join(c.lines, "\n") + "\n") }

func needRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("run this with sudo")
	}
	return nil
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %s", strings.Join(args, " "), bytes.TrimSpace(out))
	}
	return nil
}

func active() bool { return exec.Command("systemctl", "is-active", "-q", service).Run() == nil }

type prompt struct {
	in  *bufio.Reader
	yes bool
}

// ask returns the answer, or def for an empty one.
func (p *prompt) ask(q, def string) (string, error) {
	if p.yes {
		return def, nil
	}
	if def != "" {
		q += " [" + def + "]"
	}
	fmt.Print(q + ": ")
	s, err := p.in.ReadString('\n')
	if err != nil && s == "" {
		fmt.Println()
		return "", errors.New("setup was stopped; nothing was changed")
	}
	if s = strings.TrimSpace(s); s == "" {
		s = def
	}
	return s, nil
}

func (p *prompt) sure(q string) (bool, error) {
	s, err := p.ask(q+" (y/n)", "y")
	return strings.HasPrefix(strings.ToLower(s), "y"), err
}

// sshFrom is the address the person is connected from. sudo hides it, so this
// looks at the processes that led here.
func sshFrom() string {
	for pid := os.Getpid(); pid > 1; {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		for v := range strings.SplitSeq(string(b), "\x00") {
			if s, ok := strings.CutPrefix(v, "SSH_CLIENT="); ok {
				ip, _, _ := strings.Cut(s, " ")
				if a, err := netip.ParseAddr(ip); err == nil {
					return a.Unmap().String()
				}
			}
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		i := bytes.LastIndexByte(b, ')')
		if err != nil || i < 0 {
			return ""
		}
		var state string
		if _, err := fmt.Sscan(string(b[i+1:]), &state, &pid); err != nil {
			return ""
		}
	}
	return ""
}

func portFree(port string) bool {
	l, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func runSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	mode := fs.String("mode", "", "https: open it at https://NAME; tunnel: only through SSH")
	host := fs.String("host", "", "name or address of this server, such as panel.example.com")
	allow := fs.String("allow", "", "addresses that may open the panel, with commas in between")
	yes := fs.Bool("yes", false, "don't ask anything")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if err := needRoot(); err != nil {
		return err
	}
	old, err := os.ReadFile(confFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	c := readConf(old)
	if c.get("IWOS_AGENT_HOST") != "" && c.get("IWOS_HTTPS_HOST") == "" && c.get("IWOS_LISTEN") != localUI {
		return errors.New(confFile + " was set up by hand. Edit it there, then run: systemctl restart " + service)
	}
	q := &prompt{bufio.NewReader(os.Stdin), *yes}

	if *mode == "" {
		def := "1"
		if c.get("IWOS_LISTEN") != "" {
			def = "2"
		}
		if !q.yes {
			fmt.Print("How do you want to open the panel?\n" +
				"  1  At its own address, such as https://panel.example.com. It gets its certificate by itself.\n" +
				"  2  Only through SSH, with no web address at all.\n")
		}
		a, err := q.ask("1 or 2", def)
		if err != nil {
			return err
		}
		*mode = map[string]string{"1": "https", "2": "tunnel"}[a]
	}
	if *mode != "https" && *mode != "tunnel" {
		return errors.New("pick https or tunnel")
	}

	if *host == "" {
		what := "Name of the panel. Its DNS record has to point at this server"
		if *mode == "tunnel" {
			what = "Name or IP address your other servers can reach this one on"
		}
		if *host, err = q.ask(what, c.get("IWOS_AGENT_HOST")); err != nil {
			return err
		}
	}
	*host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(*host), "https://"), "/"))
	_, ipErr := netip.ParseAddr(*host)
	switch {
	case *mode == "https" && !domainName.MatchString(*host):
		return errors.New("a web address needs a name such as panel.example.com. Without one, use the SSH way")
	case !domainName.MatchString(*host) && ipErr != nil:
		return errors.New("that isn't a name or an IP address")
	}
	if was := c.get("IWOS_AGENT_HOST"); was != "" && was != *host {
		fmt.Printf("Servers that are attached already look for the panel at %s. Keep that name working, or attach them again.\n", was)
		if ok, err := q.sure("Change it"); err != nil || !ok {
			return errors.Join(err, errors.New("nothing was changed"))
		}
	}

	if *mode == "https" {
		if c.get("IWOS_HTTPS_HOST") == "" || !active() {
			if !portFree("443") {
				return errors.New("something else on this server uses port 443. Put the panel on a server of its own, or use the SSH way")
			}
		}
		if err := pointsHere(*host); err != nil {
			fmt.Println("Careful: " + err.Error() + ". The certificate can't be made until that is right.")
			if ok, err := q.sure("Go on anyway"); err != nil || !ok {
				return errors.Join(err, errors.New("nothing was changed"))
			}
		}
		if *allow == "" {
			def := c.get("IWOS_ALLOW")
			if def == "" {
				def = sshFrom()
			}
			if *allow, err = q.ask("Addresses that may open the panel, with commas in between", def); err != nil {
				return err
			}
		}
		if *allow == "" {
			return errors.New("name at least one address that may open the panel, with --allow")
		}
		*allow = strings.ReplaceAll(*allow, " ", "")
		list, err := prefixes(*allow)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(list, func(p netip.Prefix) bool { return p.Bits() == 0 }) {
			fmt.Println("Careful: this lets everyone on the internet reach the login page.")
		}
	}

	if len(c.lines) == 0 {
		c.lines = []string{"# Settings of the panel. The README lists them all. After a change: systemctl restart " + service}
	}
	c.set("IWOS_AGENT_HOST", *host)
	ports := []string{"8443"}
	if *mode == "https" {
		c.set("IWOS_HTTPS_HOST", *host)
		c.set("IWOS_LISTEN", "")
		c.set("IWOS_ALLOW", *allow)
		ports = append(ports, "443")
	} else {
		c.set("IWOS_HTTPS_HOST", "")
		c.set("IWOS_LISTEN", localUI)
		c.set("IWOS_ALLOW", "127.0.0.1")
	}
	if err := os.WriteFile(confFile, c.bytes(), 0o600); err != nil {
		return err
	}
	if out, err := exec.Command("ufw", "status").Output(); err == nil && bytes.Contains(out, []byte("Status: active")) {
		ok, err := q.sure("The firewall on this server is on. Open port " + strings.Join(ports, " and ") + " in it")
		if err != nil {
			return err
		}
		for _, p := range ports {
			if ok {
				if out, err := exec.Command("ufw", "allow", p+"/tcp").CombinedOutput(); err != nil {
					return fmt.Errorf("ufw: %s", bytes.TrimSpace(out))
				}
			}
		}
	}
	if err := systemctl("enable", service); err != nil {
		return err
	}
	if err := systemctl("restart", service); err != nil {
		return err
	}
	fmt.Println("Starting the panel…")
	if err := waitUp(c, 90*time.Second); err != nil {
		return err
	}
	fmt.Println("The panel is up.")
	return tellOpen(c)
}

// pointsHere checks the DNS record against this machine's own addresses.
func pointsHere(host string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return errors.New(host + " has no DNS record yet")
	}
	own, _ := net.InterfaceAddrs()
	for _, ip := range ips {
		if slices.ContainsFunc(own, func(a net.Addr) bool { n, ok := a.(*net.IPNet); return ok && n.IP.Equal(ip.IP) }) {
			return nil
		}
	}
	return fmt.Errorf("%s points to %s, which isn't an address of this server. With Cloudflare, set the record to DNS only", host, ips[0].IP)
}

// healthy asks the panel itself, the way a browser would. With a web address
// that is also what makes the certificate.
func healthy(c *conf) error {
	t := &http.Transport{}
	url := "http://" + localUI
	if h := c.get("IWOS_HTTPS_HOST"); h != "" {
		url = "https://" + h
		t.TLSClientConfig = &tls.Config{ServerName: h}
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:443")
		}
	} else if l := c.get("IWOS_LISTEN"); l != "" {
		url = "http://" + l
	}
	r, err := (&http.Client{Transport: t, Timeout: 40 * time.Second}).Get(url + "/healthz")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return errors.New(r.Status)
	}
	return nil
}

func waitUp(c *conf, long time.Duration) error {
	end := time.Now().Add(long)
	for {
		err := healthy(c)
		if err == nil {
			return nil
		}
		if time.Now().After(end) {
			if c.get("IWOS_HTTPS_HOST") != "" && active() {
				return fmt.Errorf("the panel runs, but https://%s doesn't answer properly yet: %w\nLet's Encrypt has to reach port 443 from the internet, so check the DNS record and any firewall in front of this server, DigitalOcean's cloud firewall too. The panel limits who can open it by itself. Then run: sudo iwos-panel status", c.get("IWOS_HTTPS_HOST"), err)
			}
			return fmt.Errorf("the panel didn't start: %w\nSee: journalctl -u %s -n 30", err, service)
		}
		time.Sleep(time.Second)
	}
}

// tellOpen prints where the panel is, and the setup code while it has no owner.
func tellOpen(c *conf) error {
	if h := c.get("IWOS_HTTPS_HOST"); h != "" {
		fmt.Println("\n  Open it:     https://" + h)
	} else {
		fmt.Printf("\n  On your own computer:  ssh -L 8080:%s root@%s\n  Then open:             http://localhost:8080\n", localUI, c.get("IWOS_AGENT_HOST"))
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "setup-code"))
	if err == nil {
		fmt.Println("  Setup code:  " + strings.TrimSpace(string(b)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println()
	return nil
}

func runStatus(w io.Writer) error {
	b, err := os.ReadFile(confFile)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the panel isn't set up yet. Run: sudo iwos-panel setup")
	}
	if err != nil {
		return needRoot()
	}
	c := readConf(b)
	fmt.Fprintln(w, "Version "+version)
	if !active() {
		return errors.New("the panel isn't running. See: journalctl -u " + service + " -n 30")
	}
	if err := healthy(c); err != nil {
		return fmt.Errorf("it runs but doesn't answer: %w", err)
	}
	fmt.Fprintln(w, "Running and answering.")
	return tellOpen(c)
}

func runResetLogin() error {
	if err := needRoot(); err != nil {
		return err
	}
	b, err := os.ReadFile(confFile)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the panel isn't set up yet. Run: sudo iwos-panel setup")
	}
	if err != nil {
		return err
	}
	c := readConf(b)
	if !active() {
		return errors.New("the panel isn't running. See: journalctl -u " + service + " -n 30")
	}
	real, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return err
	}
	tok, err := panel.NewLoginReset(real)
	if err != nil {
		return err
	}
	fmt.Println("Open this link to choose a new password and set up 2FA again for the owner:")
	if h := c.get("IWOS_HTTPS_HOST"); h != "" {
		fmt.Println("\n  https://" + h + "/reset#" + tok)
	} else {
		fmt.Printf("\n  On your own computer:  ssh -L 8080:%s root@%s\n  Then open:             http://localhost:8080/reset#%s\n", localUI, c.get("IWOS_AGENT_HOST"), tok)
	}
	fmt.Println("\nIt works once, for 30 minutes. Whoever has it can take over the panel, so don't share it.\nServers, apps, settings and team members stay as they are.")
	return nil
}
