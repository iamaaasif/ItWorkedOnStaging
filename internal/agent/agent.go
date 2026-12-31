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
	"sync/atomic"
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
	// WordPress is where its releases are downloaded from.
	WordPress string
	// MailProbe is a mail server used to see whether mail can leave directly.
	MailProbe string
	Log       *slog.Logger
	// Root is put in front of CyberPanel's paths. Only tests set it.
	Root string
	// ReleaseKey is the public half of the key that signs agents, in base64.
	ReleaseKey string

	locks  sync.Map
	nodeMu sync.Mutex
	// nginxMu keeps changes to the web server one at a time, because each one
	// tests and reloads the whole config.
	nginxMu sync.Mutex
	swapMu  sync.Mutex
	down    atomic.Pointer[[]string]
	updates updateBook
}

func New(version string) *Agent {
	wp := os.Getenv("IWOS_WP_BASE")
	if wp == "" {
		wp = "https://wordpress.org"
	}
	return &Agent{Version: version, WordPress: wp, MailProbe: "gmail-smtp-in.l.google.com:25", StateDir: "/var/lib/iwos-agent", AppsDir: "/srv/iwos/apps", TrashDir: "/srv/iwos/trash",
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
	if !exists(a.file("mode")) { // a server attached again keeps the mode it had
		mode := wire.ModeManage
		if existing(a.survey(ctx)) {
			mode = wire.ModeWatch
			fmt.Println("This server already runs something, so it is attached as watch-only. Nothing on it is changed.")
		}
		if err := writeAtomic(a.file("mode"), []byte(mode+"\n"), 0o600, 0, 0); err != nil {
			return err
		}
	}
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
	// A renewed certificate has its key in the same file; see renew.
	cert, err := tls.LoadX509KeyPair(a.file("agent.crt"), a.file("agent.crt"))
	if err != nil {
		cert, err = tls.LoadX509KeyPair(a.file("agent.crt"), a.file("agent.key"))
	}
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
	if a.mode() != wire.ModeWatch {
		a.recover(ctx)
		go a.recoverDocker(ctx)
	}
	go func() {
		for {
			if a.mode() != wire.ModeWatch {
				a.emptyTrash(ctx)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(6 * time.Hour):
			}
		}
	}()
	go a.watchDown(ctx)
	go a.watchUpdates(ctx)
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
		if peer.Event(ctx, wire.EvHello, a.hello()) != nil {
			return
		}
		a.Log.Info("linked", "panel", panel)
		os.Remove(a.pending()) // an update that got this far is good
		var s sampler
		s.sample()
		first := time.After(time.Second)
		go a.sendUpdates(ctx, peer)
		t := time.NewTicker(metricsEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-first:
			case <-t.C:
			}
			_ = peer.Event(ctx, wire.EvMetrics, a.sample(&s))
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
	// Both in one file, so that losing power in between can't leave a pair that
	// doesn't match. The second file is for an older agent.
	return errors.Join(
		writeAtomic(a.file("agent.crt"), append([]byte(rep.Cert), key...), 0o600, 0, 0),
		writeAtomic(a.file("agent.key"), key, 0o600, 0, 0))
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
	if a.mode() == wire.ModeWatch && !wire.ReadOnly[op] && !wire.ThroughCyberPanel[op] {
		return nil, errors.New("this server is watch-only, so the agent changes nothing on it; allow changes on the server's page first")
	}
	switch op {
	case wire.OpSurvey:
		return a.survey(ctx), nil
	case wire.OpModeSet:
		return into(body, func(r wire.Mode) (any, error) { return nil, a.setMode(r.Mode) })
	case wire.OpServices:
		return services(ctx)

	case wire.OpCyber:
		return a.cyberStatus(), nil
	case wire.OpCyberConnect:
		return into(body, func(r wire.CyberConnect) (any, error) { return nil, a.cyberConnect(ctx, r.Token) })
	case wire.OpCyberDisconnect:
		return nil, a.cyberDisconnect()
	case wire.OpCyberSites:
		return a.cyberSites(ctx)
	case wire.OpCyberBoxes:
		return into(body, func(r wire.CyberDomain) (any, error) { return a.cyberBoxes(ctx, r) })
	case wire.OpCyberSiteAdd:
		return into(body, func(r wire.CyberSiteAdd) (any, error) { return nil, a.cyberSiteAdd(ctx, r, emit) })
	case wire.OpCyberSiteDelete:
		return into(body, func(r wire.CyberDomain) (any, error) { return nil, a.cyberSiteDelete(ctx, r) })
	case wire.OpCyberSSL:
		return into(body, func(r wire.CyberDomain) (any, error) { return a.cyberSSL(ctx, r) })
	case wire.OpCyberBoxSave:
		return into(body, func(r wire.CyberBox) (any, error) { return nil, a.cyberBoxSave(ctx, r) })
	case wire.OpCyberBoxDelete:
		return into(body, func(r wire.CyberBox) (any, error) { return nil, a.cyberBoxDelete(ctx, r.Address) })

	case wire.OpDockerList:
		return a.dockerList(ctx)
	case wire.OpDockerInfo:
		return into(body, func(r wire.DockerRef) (any, error) { return a.dockerInfo(ctx, r) })
	case wire.OpDockerLogs:
		return into(body, func(r wire.DockerAction) (any, error) { return nil, a.dockerLogs(ctx, r, emit) })
	case wire.OpDockerEnv:
		return into(body, func(r wire.DockerRef) (any, error) { return a.dockerEnv(ctx, r) })
	case wire.OpDockerFile:
		return into(body, func(r wire.DockerRef) (any, error) { return a.dockerFile(ctx, r) })
	case wire.OpDockerDBs:
		return into(body, func(r wire.DockerDBList) (any, error) { return dockerDBs(ctx, r) })
	case wire.OpHostDBs:
		return into(body, func(r wire.DockerDBList) (any, error) { return hostDBs(ctx, r) })
	case wire.OpDockerDBTables:
		return into(body, func(r wire.DockerDBRef) (any, error) { return dockerDBTables(ctx, r) })
	case wire.OpDockerDBRows:
		return into(body, func(r wire.DockerDBRows) (any, error) { return dockerDBRows(ctx, r) })
	case wire.OpDockerDBSlow:
		return into(body, func(r wire.DockerDBRef) (any, error) { return dockerDBSlow(ctx, r) })
	case wire.OpDockerDBQuery:
		return into(body, func(r wire.DockerDBSQL) (any, error) { return dockerDBQuery(ctx, r) })
	case wire.OpMongoCount:
		return into(body, func(r wire.MongoWrite) (any, error) { return mongoCount(ctx, r) })
	case wire.OpDBSave:
		return into(body, func(r wire.DBSave) (any, error) { return a.dbSave(ctx, r, emit) })
	case wire.OpDBLoad:
		return into(body, func(r wire.DBLoad) (any, error) { return nil, a.dbLoad(ctx, r, emit) })
	case wire.OpDBWrite:
		return into(body, func(r wire.DockerDBSQL) (any, error) { return dbWrite(ctx, r) })
	case wire.OpMongoWrite:
		return into(body, func(r wire.MongoWrite) (any, error) { return mongoWrite(ctx, r) })
	case wire.OpRunList:
		return a.runApps(ctx)
	case wire.OpRunLogs:
		return into(body, func(r wire.RunRef) (any, error) { return nil, a.runLogs(ctx, r, emit) })
	case wire.OpRunLogZip:
		return into(body, func(r wire.RunRef) (any, error) { return nil, a.runLogZip(ctx, r, emitter(emit)) })
	case wire.OpRunLogDrop:
		return into(body, func(r wire.RunRef) (any, error) { return nil, a.runLogEmpty(ctx, r) })
	case wire.OpRunAction:
		return into(body, func(r wire.RunAction) (any, error) { return nil, a.runAction(ctx, r) })
	case wire.OpRunUpdate:
		return into(body, func(r wire.RunUpdate) (any, error) { return nil, a.runUpdate(ctx, r, emit) })

	case wire.OpDockerImages:
		return a.dockerImages(ctx)
	case wire.OpDockerClean:
		return into(body, func(r wire.DockerClean) (any, error) { return a.dockerClean(ctx, r, emit) })
	case wire.OpDockerAction:
		return into(body, func(r wire.DockerAction) (any, error) { return nil, a.dockerAction(ctx, r) })
	case wire.OpDockerDeploy:
		return into(body, func(r wire.DockerDeploy) (any, error) { return a.dockerDeploy(ctx, r, emit) })
	case wire.OpDockerEnvSave:
		return into(body, func(r wire.DockerEnvSave) (any, error) { return nil, a.dockerEnvSave(ctx, r, emit) })
	case wire.OpDockerSave:
		return into(body, func(r wire.DockerFileSave) (any, error) { return nil, a.dockerFileSave(ctx, r, emit) })
	case wire.OpDockerCreate:
		return into(body, func(r wire.DockerCreate) (any, error) { return a.dockerCreate(ctx, r) })
	case wire.OpDockerRemove:
		return into(body, func(r wire.DockerSpec) (any, error) { return nil, a.dockerRemove(ctx, r, emit) })
	case wire.OpDockerInstall:
		return nil, a.installDocker(ctx, emit)
	case wire.OpDockerLogin:
		return into(body, func(r wire.DockerLogin) (any, error) { return nil, dockerLogin(ctx, r) })
	case wire.OpDockerBackup:
		return into(body, func(r wire.DockerBackup) (any, error) { return a.dockerBackup(ctx, r, emit) })
	case wire.OpDockerRestore:
		return into(body, func(r wire.DockerRestore) (any, error) { return nil, a.dockerRestore(ctx, r, emit) })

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
	case wire.OpFileZip:
		return into(body, func(r wire.FileRef) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return nil, f.zip(ctx, r.Path, emitter(emit)) })
		})
	case wire.OpFileUnzip:
		return into(body, func(r wire.FileRef) (any, error) {
			return files(r.App, func(f *appFiles) (any, error) { return f.unzip(ctx, r.Path) })
		})

	case wire.OpPlaceList:
		return into(body, func(r wire.Place) (any, error) {
			return a.inPlace(ctx, r, func(p *place) (any, error) { return p.list(r.Path) })
		})
	case wire.OpPlaceRead:
		return into(body, func(r wire.PlaceRead) (any, error) {
			return a.inPlace(ctx, r.Place, func(p *place) (any, error) { return p.read(r) })
		})
	case wire.OpPlaceSize:
		return into(body, func(r wire.Place) (any, error) {
			return a.inPlace(ctx, r, func(p *place) (any, error) { return p.size(ctx, r.Path) })
		})
	case wire.OpPlaceZip:
		return into(body, func(r wire.Place) (any, error) {
			return a.inPlace(ctx, r, func(p *place) (any, error) { return nil, p.zip(ctx, r.Path, emitter(emit)) })
		})

	case wire.OpStackInfo:
		s := stack()
		c, _ := findCaddy(ctx)
		s.Caddy = c != nil
		return s, nil
	case wire.OpStackInstall:
		return into(body, func(r wire.StackInstall) (any, error) { return a.installStack(ctx, r.Stack, emit) })
	case wire.OpAppSetup:
		return into(body, func(r wire.AppSetup) (any, error) { return nil, a.setupWordPress(ctx, r, emit) })
	case wire.OpAppURL:
		return into(body, func(r wire.AppURL) (any, error) { return nil, a.moveWordPress(ctx, r.Spec, r.URL, emit) })
	case wire.OpSiteApply:
		return into(body, func(r wire.Site) (any, error) { return nil, a.applySite(ctx, r) })
	case wire.OpSiteRemove:
		return into(body, func(r wire.SiteRef) (any, error) { return nil, a.removeSite(ctx, r.Host) })

	case wire.OpDBCreate:
		return into(body, func(r wire.AppDB) (any, error) { return nil, a.createDB(ctx, r.App, r.Database) })
	case wire.OpDBDrop:
		return into(body, func(r wire.AppDB) (any, error) { return nil, a.dropDB(ctx, r.App, r.Name) })
	case wire.OpDBGrant:
		return into(body, func(r wire.DBGrant) (any, error) {
			return nil, a.grantDB(ctx, r, func(l string) { _ = emit(wire.Progress{Step: "Database", Line: l}) })
		})

	case wire.OpDBSlow:
		return into(body, func(r wire.Database) (any, error) { return a.dbSlow(ctx, r) })
	case wire.OpDBTables:
		return into(body, func(r wire.Database) (any, error) { return a.dbTables(ctx, r) })
	case wire.OpDBRows:
		return into(body, func(r wire.DBRows) (any, error) { return a.dbRows(ctx, r) })
	case wire.OpDBQuery:
		return into(body, func(r wire.DBSQL) (any, error) { return a.dbQuery(ctx, r) })
	case wire.OpDBChange:
		return into(body, func(r wire.DBSQL) (any, error) { return a.dbChange(ctx, r) })

	case wire.OpConfigBackup:
		return into(body, func(r wire.ConfigBackup) (any, error) { return a.backupConfig(ctx, r, emit) })
	case wire.OpBackupRun:
		return into(body, func(r wire.BackupRun) (any, error) { return a.backup(ctx, r, emit) })
	case wire.OpBackupRestore:
		return into(body, func(r wire.Restore) (any, error) { return a.restoreBackup(ctx, r, emit) })
	case wire.OpBackupForget:
		return into(body, func(r wire.SnapshotRef) (any, error) { return nil, a.backupForget(ctx, r) })
	case wire.OpBackupDump:
		return into(body, func(r wire.BackupDump) (any, error) { return nil, a.dumpBackup(ctx, r, emit) })
	case wire.OpBackupTest:
		return into(body, func(r wire.Repo) (any, error) { return nil, a.resticTest(ctx, r) })

	case wire.OpSecurity:
		return a.security(ctx)
	case wire.OpSecurityApply:
		return into(body, func(r wire.Security) (any, error) { return nil, a.applySecurity(ctx, r, emit) })
	case wire.OpMailApply:
		return into(body, func(r wire.MailSetup) (any, error) { return a.applyMail(ctx, r, emit) })
	case wire.OpMailStatus:
		return a.mailStatus(ctx)
	case wire.OpMailQueue:
		return into(body, func(r wire.MailQueue) (any, error) { return nil, mailQueueAction(ctx, r) })
	case wire.OpMailLogs:
		return nil, mailLogs(ctx, emit)
	case wire.OpMailBackup:
		return into(body, func(r wire.MailBackup) (any, error) { return a.backupMail(ctx, r, emit) })
	case wire.OpMailRestore:
		return into(body, func(r wire.MailRestore) (any, error) { return nil, a.restoreMail(ctx, r, emit) })

	case wire.OpGuard:
		return a.guard(ctx)
	case wire.OpGuardApply:
		return into(body, func(r wire.Guard) (any, error) { return nil, a.applyGuard(ctx, r, emit) })
	case wire.OpGuardBan:
		return into(body, func(r wire.GuardBan) (any, error) { return nil, a.ban(ctx, r) })
	case wire.OpReboot:
		return nil, reboot(ctx)
	case wire.OpAgentUpdate:
		return into(body, func(r wire.AgentUpdate) (any, error) { return nil, a.update(ctx, r) })
	}
	return nil, fmt.Errorf("this agent doesn't know the operation %q; it may need an update", op)
}
