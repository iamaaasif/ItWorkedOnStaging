// Package agent runs on every managed server. It dials out to the panel, so it
// needs no open port, and it accepts only the typed operations in package wire.
package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/pki"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const metricsEvery = 5 * time.Second

type Agent struct {
	Version  string
	StateDir string // /var/lib/iwos-agent
	AppsDir  string // /srv/iwos/apps
	TrashDir string // /srv/iwos/trash
	NodeDir  string // /opt/iwos/node
	Drain    time.Duration
	Log      *slog.Logger

	locks  sync.Map
	nodeMu sync.Mutex
}

func New(version string) *Agent {
	return &Agent{Version: version, StateDir: "/var/lib/iwos-agent", AppsDir: "/srv/iwos/apps", TrashDir: "/srv/iwos/trash",
		NodeDir: "/opt/iwos/node", Drain: 3 * time.Second, Log: slog.Default()}
}

type config struct {
	Panel string `json:"panel"` // host:port
}

// EnrollRequest and EnrollReply are exchanged once, when a server is attached.
type EnrollRequest struct {
	Token string `json:"token"`
	CSR   string `json:"csr"`
}
type EnrollReply struct {
	CA   string `json:"ca"`
	Cert string `json:"cert"`
}

func (a *Agent) file(name string) string { return filepath.Join(a.StateDir, name) }

// Enroll trades a one-time token for a certificate. The panel is recognised by
// the pinned key from the install command, not by a public certificate.
func (a *Agent) Enroll(ctx context.Context, panel, pin, token string) error {
	key, csr, err := pki.NewAgentKey()
	if err != nil {
		return err
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, // replaced by the pin check below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || pki.Pin(cs.PeerCertificates[0]) != pin {
				return errors.New("this is not the panel the install command was made for")
			}
			return nil
		}}
	var rep EnrollReply
	if err := post(ctx, tc, "https://"+panel+"/enroll", EnrollRequest{Token: token, CSR: string(csr)}, &rep); err != nil {
		return err
	}
	if err := os.MkdirAll(a.StateDir, 0o711); err != nil {
		return err
	}
	cfg, _ := json.Marshal(config{Panel: panel})
	return errors.Join(
		writeAtomic(a.file("agent.key"), key, 0o600, 0, 0),
		writeAtomic(a.file("agent.crt"), []byte(rep.Cert), 0o600, 0, 0),
		writeAtomic(a.file("ca.crt"), []byte(rep.CA), 0o600, 0, 0),
		writeAtomic(a.file("config.json"), cfg, 0o600, 0, 0))
}

func post(ctx context.Context, tc *tls.Config, url string, in, out any) error {
	b, _ := json.Marshal(in)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{TLSClientConfig: tc}
	defer tr.CloseIdleConnections()
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("panel answered %s: %s", res.Status, bytes.TrimSpace(body))
	}
	return json.Unmarshal(body, out)
}

func (a *Agent) tlsConfig() (*tls.Config, *x509.Certificate, error) {
	ca, err := os.ReadFile(a.file("ca.crt"))
	if err != nil {
		return nil, nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, nil, errors.New("ca.crt is damaged")
	}
	cert, err := tls.LoadX509KeyPair(a.file("agent.crt"), a.file("agent.key"))
	if err != nil {
		return nil, nil, err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{cert}}, leaf, nil
}

// Run keeps the link up until ctx ends. Apps keep running without it.
func (a *Agent) Run(ctx context.Context) error {
	var cfg config
	b, err := os.ReadFile(a.file("config.json"))
	if err != nil {
		return fmt.Errorf("this server isn't enrolled yet: %w", err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	go func() {
		for {
			a.emptyTrash(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(6 * time.Hour):
			}
		}
	}()
	wait := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := a.link(ctx, cfg.Panel)
		if ctx.Err() != nil {
			break
		}
		if time.Since(start) > time.Minute {
			wait = time.Second
		}
		a.Log.Warn("link down", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait + rand.N(wait)): // spread out, so a panel restart isn't a stampede
		}
		wait = min(wait*2, 30*time.Second)
	}
	return nil
}

func (a *Agent) link(ctx context.Context, panel string) error {
	tc, leaf, err := a.tlsConfig()
	if err != nil {
		return err
	}
	if time.Until(leaf.NotAfter) < pki.RenewBefore {
		if err := a.renew(ctx, tc, panel); err != nil {
			a.Log.Warn("certificate renewal failed", "err", err)
		} else if tc, _, err = a.tlsConfig(); err != nil {
			return err
		}
	}
	dc, cancel := context.WithTimeout(ctx, 20*time.Second)
	ws, _, err := websocket.Dial(dc, "wss://"+panel+"/link", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}})
	cancel()
	if err != nil {
		return err
	}
	peer := wire.NewPeer(ws, a.handle, nil)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		if peer.Event(ctx, wire.EvHello, hello(a.Version)) != nil {
			return
		}
		a.Log.Info("linked", "panel", panel)
		var s sampler
		s.sample()
		first := time.After(time.Second)
		t := time.NewTicker(metricsEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-first:
			case <-t.C:
			}
			_ = peer.Event(ctx, wire.EvMetrics, s.sample())
		}
	}()
	return peer.Run(ctx)
}

func (a *Agent) renew(ctx context.Context, tc *tls.Config, panel string) error {
	key, csr, err := pki.NewAgentKey()
	if err != nil {
		return err
	}
	var rep EnrollReply
	if err := post(ctx, tc, "https://"+panel+"/renew", EnrollRequest{CSR: string(csr)}, &rep); err != nil {
		return err
	}
	return errors.Join(
		writeAtomic(a.file("agent.key"), key, 0o600, 0, 0),
		writeAtomic(a.file("agent.crt"), []byte(rep.Cert), 0o600, 0, 0))
}

// into decodes a request body and passes it on.
func into[T any](body json.RawMessage, fn func(T) (any, error)) (any, error) {
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	return fn(v)
}

func (a *Agent) handle(ctx context.Context, op string, body json.RawMessage, emit func(any) error) (any, error) {
	files := func(app string, fn func(*appFiles) (any, error)) (any, error) {
		f, err := a.openApp(app)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return fn(f)
	}
	switch op {
	case wire.OpServices:
		return services(ctx)
	case wire.OpServiceAction:
		return into(body, func(r wire.ServiceAction) (any, error) { return nil, serviceAction(ctx, r) })
	case wire.OpAppProvision:
		return into(body, func(r wire.AppSpec) (any, error) { return a.provision(ctx, r) })
	case wire.OpAppDeploy:
		return into(body, func(r wire.Deploy) (any, error) { return a.deploy(ctx, r, emit) })
	case wire.OpAppActivate:
		return into(body, func(r wire.Activate) (any, error) { return a.activate(ctx, r, emit) })
	case wire.OpAppStatus:
		return into(body, func(r wire.AppRef) (any, error) { return a.appStatus(ctx, r.App) })
	case wire.OpAppLogs:
		return into(body, func(r wire.AppRef) (any, error) { return nil, a.appLogs(ctx, r.App, emit) })
	case wire.OpAppTrash:
		return into(body, func(r wire.AppRef) (any, error) { return nil, a.trashApp(ctx, r.App) })
	case wire.OpAppRestore:
		return into(body, func(r wire.Activate) (any, error) { return a.restoreApp(ctx, r, emit) })
	case wire.OpFileList:
		return into(body, func(r wire.FileRef) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return f.list(r.Path) })
		})
	case wire.OpFileRead:
		return into(body, func(r wire.FileRead) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return f.read(r) })
		})
	case wire.OpFileWrite:
		return into(body, func(r wire.FileWrite) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return f.write(r) })
		})
	case wire.OpFileMkdir:
		return into(body, func(r wire.FileRef) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return nil, f.mkdir(r.Path) })
		})
	case wire.OpFileRename:
		return into(body, func(r wire.FileRename) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return nil, f.rename(r) })
		})
	case wire.OpFileTrash:
		return into(body, func(r wire.FileRef) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) {
				p, err := f.mustWrite(r.Path)
				if err != nil {
					return nil, err
				}
				return f.toTrash(p, "deleted")
			})
		})
	case wire.OpFileTrashed:
		return into(body, func(r wire.AppRef) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return f.trashed() })
		})
	case wire.OpFileRestore:
		return into(body, func(r wire.FileRestore) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return f.restore(r.ID) })
		})
	case wire.OpFileSearch:
		return into(body, func(r wire.FileSearch) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return nil, f.search(ctx, r.Query, emit) })
		})
	}
	return nil, fmt.Errorf("this agent doesn't know the operation %q; it may need an update", op)
}
