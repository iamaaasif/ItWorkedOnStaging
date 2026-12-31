// Command iwos-panel is the ItWorkedOnStaging dashboard: web UI, API and agent
// hub in one binary.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/panel"
	"github.com/iamaaasif/ItWorkedOnStaging/web"
)

var version = "dev"

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func prefixes(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for s := range strings.SplitSeq(list, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if ip, err := netip.ParseAddr(s); err == nil {
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		n, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("%q isn't an address or a network such as 10.8.0.0/24", s)
		}
		out = append(out, n)
	}
	return out, nil
}

const usage = `Usage: sudo iwos-panel COMMAND

  setup            Choose the address and who may open the panel, and start it
  status           Is it running, and where to open it
  update           Install the newest release; --check only looks
  token            Save a GitHub token for updates, if the repository is private
  backup [FILE]    Save the panel's data and settings
  restore FILE     Put such a backup back, here or on a new server
  reset-login      Forgot the password or lost the phone: a link to set new ones
  version
  serve            Run the panel; the service does this
`

func main() {
	cmd := "help"
	var args []string
	if len(os.Args) > 1 {
		cmd, args = os.Args[1], os.Args[2:]
	} else if os.Getenv("IWOS_AGENT_HOST") != "" {
		cmd = "serve"
	}
	var err error
	switch cmd {
	case "serve":
		if err := run(); err != nil {
			slog.Error("iwos-panel", "err", err)
			os.Exit(1)
		}
	case "setup":
		err = runSetup(args)
	case "status":
		err = runStatus(os.Stdout)
	case "update":
		err = runUpdate(args)
	case "token":
		err = runToken()
	case "backup":
		err = runBackup(args)
	case "restore":
		err = runRestore(args)
	case "reset-login":
		err = runResetLogin()
	case "version":
		fmt.Println(version)
	default:
		fmt.Print(usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	allow, err := prefixes(os.Getenv("IWOS_ALLOW"))
	if err != nil {
		return fmt.Errorf("IWOS_ALLOW: %w", err)
	}
	trust, err := prefixes(os.Getenv("IWOS_TRUST_PROXY"))
	if err != nil {
		return fmt.Errorf("IWOS_TRUST_PROXY: %w", err)
	}
	team, aud := os.Getenv("IWOS_ACCESS_TEAM"), os.Getenv("IWOS_ACCESS_AUD")
	if (team == "") != (aud == "") {
		return errors.New("set both IWOS_ACCESS_TEAM and IWOS_ACCESS_AUD to check for Cloudflare Access")
	}
	if len(allow) == 0 && team == "" {
		return errors.New("say who may open the panel: set IWOS_ALLOW to your addresses, such as 203.0.113.7,10.8.0.0/24, or IWOS_ACCESS_TEAM and IWOS_ACCESS_AUD for Cloudflare Access. To really let everyone reach the login page, set IWOS_ALLOW=0.0.0.0/0,::/0")
	}
	accessURL := ""
	if team != "" {
		if !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(team) {
			return errors.New("IWOS_ACCESS_TEAM is only the name before .cloudflareaccess.com")
		}
		accessURL = "https://" + team + ".cloudflareaccess.com"
	}
	agentHost := os.Getenv("IWOS_AGENT_HOST")
	if agentHost == "" {
		return errors.New("set IWOS_AGENT_HOST to the name or address your servers can reach this panel on")
	}
	agentListen := env("IWOS_AGENT_LISTEN", ":8443")
	_, port, err := net.SplitHostPort(agentListen)
	if err != nil {
		return err
	}
	data := env("IWOS_DATA", "data")
	httpsHost, listen := os.Getenv("IWOS_HTTPS_HOST"), "127.0.0.1:8080"
	if httpsHost != "" {
		listen = ":443"
	}
	p, err := panel.Open(panel.Config{
		DataDir: data, AgentHost: agentHost, AgentPort: env("IWOS_AGENT_PORT", port),
		AgentDir: env("IWOS_AGENT_DIR", "bin"), Allow: allow, TrustProxy: trust,
		Version: version, AccessURL: accessURL, AccessAUD: aud,
		DOBase: env("IWOS_DO_API", "https://api.digitalocean.com"), CFBase: env("IWOS_CF_API", "https://api.cloudflare.com/client/v4"),
		ACMEDir: env("IWOS_ACME_DIR", acme.LetsEncryptURL), DNS: os.Getenv("IWOS_DNS"), PrivateIPs: os.Getenv("IWOS_TEST") == "1",
	}, slog.Default())
	if err != nil {
		return err
	}

	ui := &http.Server{Addr: env("IWOS_LISTEN", listen), Handler: p.Handler(web.UI()),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute}
	agents := &http.Server{Addr: agentListen, Handler: p.AgentHandler(), TLSConfig: p.AgentTLS(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 30 * time.Second,
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}

	// Both ports can be open to the internet, and connections take memory.
	uiPort, err := listenCapped(ui.Addr, 100, 1000, trust)
	if err != nil {
		return errors.Join(err, p.Close())
	}
	agentPort, err := listenCapped(agents.Addr, 100, 2000, nil)
	if err != nil {
		return errors.Join(err, p.Close())
	}
	errs := make(chan error, 2)
	go func() {
		if httpsHost == "" {
			errs <- ui.Serve(uiPort)
			return
		}
		// Let's Encrypt checks the name on this same port, before a request
		// gets as far as the list of allowed addresses.
		certs := &autocert.Manager{Prompt: autocert.AcceptTOS, HostPolicy: autocert.HostWhitelist(httpsHost), Cache: autocert.DirCache(filepath.Join(data, "https")),
			Client: &acme.Client{DirectoryURL: env("IWOS_ACME_DIR", acme.LetsEncryptURL), UserAgent: "iwos-panel"}}
		ui.TLSConfig = certs.TLSConfig()
		ui.TLSConfig.MinVersion = tls.VersionTLS12
		ui.ErrorLog = slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)
		errs <- ui.ServeTLS(uiPort, "", "")
	}()
	go func() { errs <- agents.ServeTLS(agentPort, "", "") }()
	slog.Info("panel is up", "ui", ui.Addr, "agents", agentListen, "version", version)
	if t := p.SetupToken(); t != "" {
		slog.Info("first run: open the panel and enter this setup code", "code", t)
	}
	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	// Open live streams never end by themselves, so don't wait long for them.
	sc, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = ui.Shutdown(sc)
	_ = ui.Close()
	_ = agents.Close()
	return errors.Join(err, p.Close())
}
