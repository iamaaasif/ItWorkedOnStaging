// Package panel is the central dashboard: web API, agent hub and provider sync.
package panel

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/pki"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

type Config struct {
	DataDir    string
	AgentHost  string // name or address agents dial
	AgentPort  string
	AgentDir   string // folder with the iwos-agent-linux-* binaries
	Allow      []netip.Prefix
	TrustProxy []netip.Prefix
	AccessURL  string // the Cloudflare Access team, https://name.cloudflareaccess.com
	AccessAUD  string
	Version    string

	// Where the services are. Only tests change these.
	DOBase, CFBase, ACMEDir string
	DNS                     string // resolver to ask, host:port
	PrivateIPs              bool   // allow pointing domains at private addresses
}

type Panel struct {
	Log   *slog.Logger
	cfg   Config
	db    *sql.DB
	vault *vault
	ca    *pki.CA
	bus   bus
	hub   hub
	usage usageBook

	siteRoots *x509.CertPool // only tests set it
	tries     throttle
	do        doSync

	ctx     context.Context
	stop    context.CancelFunc
	opened  time.Time
	wg      sync.WaitGroup
	jobMu   sync.Mutex
	jobStop map[int64]context.CancelFunc
	jobDone map[int64]chan struct{}
	turns   sync.Map // server id -> chan struct{}, so one server makes one backup at a time
	staged  sync.Map // id -> *stagedEnv, opened env var backups that wait for a confirmation

	resetMu sync.Mutex
	allowMu sync.Mutex
	allowed atomic.Pointer[[]netip.Prefix] // added in the panel, besides cfg.Allow

	setupToken string
	setupTOTP  []byte
	dummyHash  string
}

func Open(cfg Config, log *slog.Logger) (*Panel, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	p := &Panel{Log: log, cfg: cfg, opened: time.Now(), jobStop: map[int64]context.CancelFunc{}, jobDone: map[int64]chan struct{}{}}
	p.ctx, p.stop = context.WithCancel(context.Background())
	p.bus.subs = map[chan event]func(string) bool{}
	p.hub.links = map[string]*link{}
	p.tries.m = map[string]*strikes{}
	var err error
	if p.db, err = openDB(filepath.Join(cfg.DataDir, "panel.db")); err != nil {
		return nil, err
	}
	if p.vault, err = openVault(p.db, cfg.DataDir); err != nil {
		return nil, err
	}
	if p.ca, err = pki.Open(filepath.Join(cfg.DataDir, "pki"), cfg.AgentHost); err != nil {
		return nil, err
	}
	p.dummyHash = hashPassword("nobody has this password")
	need, err := p.needsSetup(p.ctx)
	if err != nil {
		return nil, err
	}
	code := filepath.Join(cfg.DataDir, "setup-code") // for iwos-panel setup and status to show
	_ = os.Remove(code)
	if need {
		p.setupToken, p.setupTOTP = hex.EncodeToString(random(12)), random(20)
		if err := os.WriteFile(code, []byte(p.setupToken+"\n"), 0o600); err != nil {
			return nil, err
		}
	}
	if _, err := p.db.Exec("UPDATE jobs SET status='interrupted', error='the panel was restarted', finished_at=? WHERE status='running'", now()); err != nil {
		return nil, err
	}
	if _, err := p.db.Exec("UPDATE releases SET status='failed', error='the panel was restarted' WHERE status='running'"); err != nil {
		return nil, err
	}
	if err := p.loadAllowed(p.ctx); err != nil {
		return nil, err
	}
	p.background(p.clean, time.Hour)
	p.background(p.loadAllowed, time.Minute) // invitations run out
	p.background(p.refreshDO, time.Minute)
	p.background(p.renewCerts, 10*time.Minute)
	p.background(p.runPlans, time.Minute)
	p.background(p.tellAlerts, time.Minute)
	p.background(p.sendNews, 15*time.Second)
	p.background(p.writeUsage, 5*time.Minute)
	p.background(p.runChecks, 5*time.Second)
	return p, nil
}

// SetupToken is the code that proves the first visitor can read the log. It is
// empty once the panel has an owner.
func (p *Panel) SetupToken() string { return p.setupToken }

// Close stops background work and waits for it, so nothing is cut off mid-write.
func (p *Panel) Close() error {
	p.stop()
	p.wg.Wait()
	if err := p.writeUsage(context.Background()); err != nil {
		p.Log.Error("usage", "err", err)
	}
	return p.db.Close()
}

func (p *Panel) background(fn func(context.Context) error, every time.Duration) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			if err := fn(p.ctx); err != nil && p.ctx.Err() == nil {
				p.Log.Error("background task", "err", err)
			}
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
}

// clean removes what has outlived its use.
func (p *Panel) clean(ctx context.Context) error {
	t := now()
	purge := t - wire.TrashDays*day
	if err := p.purgeApps(ctx, purge); err != nil {
		return err
	}
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{"DELETE FROM sessions WHERE created_at<?", t - int64(sessionLife.Seconds())},
		{"DELETE FROM confirms WHERE expires_at<?", t},
		{"DELETE FROM invites WHERE expires_at<?", t},
		{"DELETE FROM news WHERE at<?", t - 7*day},
		{"DELETE FROM jobs WHERE status<>'running' AND finished_at<?", t - 90*day},
	} {
		if _, err := p.db.ExecContext(ctx, q.sql, q.arg); err != nil {
			return fmt.Errorf("clean: %w", err)
		}
	}
	return errors.Join(p.cleanUsage(ctx), p.cleanChecks(ctx))
}

// purgeApps forgets apps whose time in the trash is over. Their backups stay
// until someone deletes those.
func (p *Panel) purgeApps(ctx context.Context, before int64) error {
	gone, err := p.apps(ctx, "a.deleted_at>0 AND a.deleted_at<?", before)
	if err != nil {
		return err
	}
	for _, a := range gone {
		ds, err := p.domains(ctx, "d.app_id=?", a.ID)
		if err != nil {
			return err
		}
		for i := range ds {
			if err = p.dropDomain(ctx, &ds[i]); err != nil {
				break
			}
		}
		if err != nil { // tried again in an hour
			p.Log.Warn("a deleted app's domain is still there", "app", a.Name, "err", err)
			continue
		}
		if err := p.forgetApps(ctx, "id=?", a.ID); err != nil {
			return err
		}
	}
	return nil
}

// forgetApps removes everything the panel knows about some apps. where is
// always a constant from this package.
func (p *Panel) forgetApps(ctx context.Context, where string, arg any) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	which := "(SELECT id FROM apps WHERE " + where + ")"
	for _, q := range []string{
		"DELETE FROM env_vars WHERE app_id IN " + which,
		"DELETE FROM env_history WHERE app_id IN " + which,
		"DELETE FROM plans WHERE kind='app' AND app_id IN " + which,
		"UPDATE snapshots SET app_id=0 WHERE kind='app' AND app_id IN " + which, // the number may be used again
		"DELETE FROM tags WHERE kind='app' AND ref IN (SELECT CAST(id AS TEXT) FROM apps WHERE " + where + ")",
		"DELETE FROM domains WHERE app_id<>0 AND app_id IN " + which,
		"DELETE FROM apps WHERE " + where,
	} {
		if _, err := tx.Exec(q, arg); err != nil {
			return fmt.Errorf("forget apps: %w", err)
		}
	}
	return tx.Commit()
}
