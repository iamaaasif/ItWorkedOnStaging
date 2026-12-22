// Package panel is the central dashboard: web API, agent hub and provider sync.
package panel

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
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
	DOBase     string // for tests
	Version    string
}

type Panel struct {
	Log   *slog.Logger
	cfg   Config
	db    *sql.DB
	vault *vault
	ca    *pki.CA
	bus   bus
	hub   hub
	tries throttle
	do    doSync

	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	jobMu   sync.Mutex
	jobStop map[int64]context.CancelFunc

	setupToken string
	setupTOTP  []byte
	dummyHash  string
}

func Open(cfg Config, log *slog.Logger) (*Panel, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	p := &Panel{Log: log, cfg: cfg, jobStop: map[int64]context.CancelFunc{}}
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
	if need {
		p.setupToken, p.setupTOTP = hex.EncodeToString(random(12)), random(20)
	}
	if _, err := p.db.Exec("UPDATE jobs SET status='interrupted', error='the panel was restarted', finished_at=? WHERE status='running'", now()); err != nil {
		return nil, err
	}
	if _, err := p.db.Exec("UPDATE releases SET status='failed', error='the panel was restarted' WHERE status='running'"); err != nil {
		return nil, err
	}
	p.background(p.clean, time.Hour)
	p.background(p.refreshDO, time.Minute)
	return p, nil
}

// SetupToken is the code that proves the first visitor can read the log. It is
// empty once the panel has an owner.
func (p *Panel) SetupToken() string { return p.setupToken }

// Close stops background work and waits for it, so nothing is cut off mid-write.
func (p *Panel) Close() error {
	p.stop()
	p.wg.Wait()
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
	const day = 86400
	purge := t - wire.TrashDays*day
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{"DELETE FROM sessions WHERE created_at<?", t - int64(sessionLife.Seconds())},
		{"DELETE FROM confirms WHERE expires_at<?", t},
		{"DELETE FROM jobs WHERE status<>'running' AND finished_at<?", t - 90*day},
		{"DELETE FROM env_vars WHERE app_id IN (SELECT id FROM apps WHERE deleted_at>0 AND deleted_at<?)", purge},
		{"DELETE FROM env_history WHERE app_id IN (SELECT id FROM apps WHERE deleted_at>0 AND deleted_at<?)", purge},
		{"DELETE FROM apps WHERE deleted_at>0 AND deleted_at<?", purge},
	} {
		if _, err := p.db.ExecContext(ctx, q.sql, q.arg); err != nil {
			return fmt.Errorf("clean: %w", err)
		}
	}
	return nil
}
