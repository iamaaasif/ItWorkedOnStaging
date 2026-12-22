// Command iwos-panel is the ItWorkedOnStaging dashboard: web UI, API and agent
// hub in one binary.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme"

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

func prefixes(key string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for s := range strings.SplitSeq(os.Getenv(key), ",") {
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
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out = append(out, n)
	}
	return out, nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	if err := run(); err != nil {
		slog.Error("iwos-panel", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	allow, err := prefixes("IWOS_ALLOW")
	if err != nil {
		return err
	}
	trust, err := prefixes("IWOS_TRUST_PROXY")
	if err != nil {
		return err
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
	p, err := panel.Open(panel.Config{
		DataDir: env("IWOS_DATA", "data"), AgentHost: agentHost, AgentPort: env("IWOS_AGENT_PORT", port),
		AgentDir: env("IWOS_AGENT_DIR", "bin"), Allow: allow, TrustProxy: trust,
		Version: version, AccessURL: accessURL, AccessAUD: aud,
		DOBase: env("IWOS_DO_API", "https://api.digitalocean.com"), CFBase: env("IWOS_CF_API", "https://api.cloudflare.com/client/v4"),
		ACMEDir: env("IWOS_ACME_DIR", acme.LetsEncryptURL), DNS: os.Getenv("IWOS_DNS"), PrivateIPs: os.Getenv("IWOS_TEST") == "1",
	}, slog.Default())
	if err != nil {
		return err
	}

	ui := &http.Server{Addr: env("IWOS_LISTEN", "127.0.0.1:8080"), Handler: p.Handler(web.UI()),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute}
	agents := &http.Server{Addr: agentListen, Handler: p.AgentHandler(), TLSConfig: p.AgentTLS(), ReadHeaderTimeout: 10 * time.Second,
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}

	errs := make(chan error, 2)
	go func() { errs <- ui.ListenAndServe() }()
	go func() { errs <- agents.ListenAndServeTLS("", "") }()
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
