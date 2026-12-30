package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/restic"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// A snapshot holds an app's shared files, its live release, its settings here
// and a dump of each database. The panel keeps the env vars.

func (a *Agent) restic(ctx context.Context, r wire.Repo) (*restic.Restic, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	bin, err := restic.Ensure(ctx, filepath.Join(filepath.Dir(a.NodeDir), "bin"))
	if err != nil {
		return nil, err
	}
	cache := filepath.Join(a.StateDir, "restic-cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	return &restic.Restic{Bin: bin, Cache: cache, Repo: r}, nil
}

func (a *Agent) dumpDir(app string) string { return filepath.Join(a.stateDir(app), "backup") }

func (a *Agent) backup(ctx context.Context, b wire.BackupRun, emit func(any) error) (*wire.BackupResult, error) {
	if err := b.Spec.Validate(); err != nil {
		return nil, err
	}
	app := b.Spec.Name
	unlock, err := a.lock(app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := a.loadState(app)
	if err != nil {
		return nil, err
	}
	var rs *restic.Restic
	if err := timed(emit, "Destination", func(line func(string)) error {
		if rs, err = a.restic(ctx, b.Repo); err != nil {
			return err
		}
		return rs.Open(ctx)
	}); err != nil {
		return nil, err
	}
	dumps := a.dumpDir(app)
	if err := errors.Join(os.RemoveAll(dumps), os.Mkdir(dumps, 0o700)); err != nil {
		return nil, err
	}
	defer os.RemoveAll(dumps)
	if len(b.DBs) > 0 {
		if err := timed(emit, "Database", func(line func(string)) error {
			for _, d := range b.DBs {
				if err := a.dumpDB(ctx, d, filepath.Join(dumps, d.Name+".sql"), line); err != nil {
					return err
				}
				if in, err := os.Stat(filepath.Join(dumps, d.Name+".sql")); err == nil {
					line(fmt.Sprintf("Dumped %s, %.1f MB", d.Name, float64(in.Size())/(1<<20)))
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	res := &wire.BackupResult{}
	if err := timed(emit, "Upload", func(line func(string)) error {
		paths := []string{a.shared(app), a.stateDir(app)}
		if st.Live != "" {
			paths = append(paths, filepath.Join(a.appDir(app), "releases", st.Live))
		}
		shared := a.shared(app)
		snap, err := rs.Backup(ctx, "iwos", "app-"+app, paths, []string{shared + "/.npm", shared + "/.cache", shared + "/tmp"}, line)
		if err != nil {
			return err
		}
		res.New = *snap
		return nil
	}); err != nil {
		return nil, err
	}
	// The backup exists now. Trouble clearing old ones must not hide that.
	err = timed(emit, "Clear old backups", func(line func(string)) error {
		left, err := rs.Prune(ctx, "app-"+app, b.Keep)
		if err != nil {
			line("Warning: " + err.Error())
			return nil
		}
		res.Left = left
		return nil
	})
	return res, err
}

func (a *Agent) restoreBackup(ctx context.Context, r wire.Restore, emit func(any) error) (*wire.ReleaseInfo, error) {
	if err := r.Spec.Validate(); err != nil {
		return nil, err
	}
	if !wire.ValidSnapshot(r.Snapshot) || !wire.ValidName(r.From) || len(r.FromDBs) != len(r.DBs) {
		return nil, errors.New("bad restore request")
	}
	for _, n := range r.FromDBs {
		if !dbName.MatchString(n) {
			return nil, errors.New("bad database name")
		}
	}
	app := r.Spec.Name
	st, err := a.loadState(app)
	if err != nil {
		return nil, err
	}
	uid, gid, err := ids(app)
	if err != nil {
		return nil, err
	}
	rs, err := a.restic(ctx, r.Repo)
	if err != nil {
		return nil, err
	}
	unlock, err := a.lock(app)
	if err != nil {
		return nil, err
	}
	locked := true
	release := func() {
		if locked {
			unlock()
			locked = false
		}
	}
	defer release()

	// Everything is fetched before anything live is touched.
	work, err := os.MkdirTemp(filepath.Join(a.appDir(app), trashFolder), "restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	oldState, oldApp := a.stateDir(r.From), a.appDir(r.From)
	get := func(from, to string) error {
		_, err := rs.Output(ctx, "restore", "--quiet", r.Snapshot+":"+from, "--target", to)
		return err
	}
	var was appState
	err = timed(emit, "Download", func(line func(string)) error {
		if err := get(oldState, work+"/state"); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(readFile(work+"/state/state.json")), &was); err != nil {
			return errors.New("the backup has no readable app state in it")
		}
		if !r.Files {
			return nil
		}
		if err := get(oldApp+"/shared", work+"/shared"); err != nil {
			return err
		}
		if was.Live != "" && wire.ValidRelease(was.Live) {
			if err := get(oldApp+"/releases/"+was.Live, work+"/release"); err != nil {
				return err
			}
			line("Release " + was.Live + " and the app's files are here")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r.Data && len(r.DBs) > 0 {
		if err := timed(emit, "Database", func(line func(string)) error {
			for i, d := range r.DBs {
				if d.Local() && !slices.Contains(st.DBs, d.Name) {
					return fmt.Errorf("the database %s doesn't belong to this app", d.Name)
				}
				if err := a.loadDB(ctx, d, filepath.Join(work, "state/backup", r.FromDBs[i]+".sql"), line); err != nil {
					return err
				}
				line("Loaded " + d.Name)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if r.Files {
		if err := timed(emit, "Files", func(line func(string)) error {
			own := func(dir string) error {
				return filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					return os.Lchown(p, uid, gid)
				})
			}
			// restic gives the folder it restores into its own mode.
			if err := errors.Join(own(work+"/shared"), os.Chmod(work+"/shared", 0o750)); err != nil {
				return err
			}
			if err := a.asApp(app, func(f *appFiles) error { _, err := f.toTrash("shared", "replaced"); return err }); err != nil {
				return err
			}
			if err := os.Rename(work+"/shared", a.shared(app)); err != nil {
				return err
			}
			// Excluded folders aren't in a backup.
			for _, d := range []string{"tmp", "logs"} {
				p := filepath.Join(a.shared(app), d)
				if os.Mkdir(p, 0o750) == nil {
					_ = os.Lchown(p, uid, gid)
				}
			}
			if was.Live != "" && exists(work+"/release") {
				if err := errors.Join(own(work+"/release"), os.Chmod(work+"/release", 0o750)); err != nil {
					return err
				}
				if to := filepath.Join(a.appDir(app), "releases", was.Live); !exists(to) {
					if err := os.Rename(work+"/release", to); err != nil {
						return err
					}
				}
				st.Live = was.Live
				if err := a.saveState(app, st); err != nil {
					return err
				}
			}
			if r.From == app { // the same app, maybe on a new server: keep its key and salts
				for _, n := range []string{"deploy_key", "deploy_key.pub", "wp-salts"} {
					if b, err := os.ReadFile(work + "/state/" + n); err == nil {
						if err := writeAtomic(filepath.Join(a.stateDir(app), n), b, 0o600, 0, 0); err != nil {
							return err
						}
					}
				}
			}
			if r.Spec.Kind == wire.KindWordPress && r.From != app {
				// The copy's config must load the copy's own database login.
				if err := a.asApp(app, func(f *appFiles) error {
					const p = "shared/public/wp-config.php"
					b, err := f.ReadFile(p)
					if err != nil {
						return nil // a site without one gets a new one below
					}
					text := strings.ReplaceAll(string(b), oldState+"/wp-secrets.php", filepath.Join(a.stateDir(app), "wp-secrets.php"))
					return f.put(p, []byte(text), uid, gid)
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	release() // activate takes the lock itself
	if st.Live == "" && (r.Spec.IsNode() || r.Spec.FromGit()) {
		return &wire.ReleaseInfo{}, nil
	}
	info, err := a.activate(ctx, wire.Activate{Spec: r.Spec, Env: r.Env}, emit)
	if err != nil {
		return nil, err
	}
	if r.URL != "" && r.Spec.Kind == wire.KindWordPress {
		return info, a.moveWordPress(ctx, r.Spec, r.URL, emit)
	}
	return info, nil
}

// configPaths are the settings worth having when a server must be set up again.
// They hold keys and passwords, which is fine: backups are encrypted.
var configPaths = []string{
	"/etc/nginx", "/etc/caddy", "/etc/php", "/etc/mysql", "/etc/redis", "/etc/ssh", "/etc/ufw", "/etc/fail2ban", "/etc/letsencrypt",
	"/etc/postfix", "/etc/dovecot", "/etc/rspamd", "/etc/apache2", "/etc/postgresql", "/etc/systemd/system", "/etc/apt",
	"/etc/cron.d", "/etc/cron.daily", "/etc/crontab", "/var/spool/cron", "/etc/sysctl.conf", "/etc/sysctl.d", "/etc/logrotate.d", "/etc/netplan",
	"/etc/fstab", "/etc/hosts", "/etc/hostname", "/etc/timezone", "/etc/passwd", "/etc/group", "/etc/sudoers", "/etc/sudoers.d", "/root/.ssh/authorized_keys",
}

func (a *Agent) backupConfig(ctx context.Context, b wire.ConfigBackup, emit func(any) error) (*wire.BackupResult, error) {
	rs, err := a.restic(ctx, b.Repo)
	if err != nil {
		return nil, err
	}
	res := &wire.BackupResult{}
	if err := timed(emit, "Server settings", func(line func(string)) error {
		if err := rs.Open(ctx); err != nil {
			return err
		}
		dir := a.file("server-info")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		pkgs, err := run(ctx, "dpkg-query", "-W", "-f", "${Package} ${Version}\n")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "packages.txt"), []byte(pkgs), 0o600); err != nil {
			return err
		}
		paths := []string{dir}
		for _, p := range configPaths {
			if exists(p) {
				paths = append(paths, p)
			}
		}
		snap, err := rs.Backup(ctx, "iwos", "config", paths, nil, line)
		if err == nil {
			res.New = *snap
		}
		return err
	}); err != nil {
		return nil, err
	}
	return res, timed(emit, "Clear old backups", func(line func(string)) error {
		left, err := rs.Prune(ctx, "config", b.Keep)
		if err != nil {
			line("Warning: " + err.Error())
			return nil
		}
		res.Left = left
		return nil
	})
}

// dumpBackup streams one part of a snapshot to the panel, for downloading.
func (a *Agent) dumpBackup(ctx context.Context, d wire.BackupDump, emit func(any) error) error {
	if !wire.ValidSnapshot(d.Snapshot) || d.App != "" && !wire.ValidName(d.App) || d.DB != "" && !dbName.MatchString(d.DB) {
		return errors.New("bad backup")
	}
	rs, err := a.restic(ctx, d.Repo)
	if err != nil {
		return err
	}
	args := []string{"dump", "--no-lock", "--archive", "zip", d.Snapshot, "/"}
	if d.App != "" {
		args = []string{"dump", "--no-lock", "--archive", "zip", d.Snapshot + ":" + a.shared(d.App), "/"}
	}
	if d.Own { // plain SQL, or MongoDB's folder of BSON files
		args = []string{"dump", "--no-lock", d.Snapshot, a.ownDumps() + "/dump.sql"}
		if d.DB == "mongo" {
			args = []string{"dump", "--no-lock", "--archive", "zip", d.Snapshot + ":" + a.ownDumps() + "/mongo", "/"}
		}
	} else if d.DB != "" {
		args = []string{"dump", "--no-lock", d.Snapshot, a.dumpDir(d.App) + "/" + d.DB + ".sql"}
	}
	return rs.Stream(ctx, emitter(emit), args...)
}

// emitter turns writes into streamed pieces.
type emitter func(any) error

func (e emitter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += 64 << 10 {
		if err := e(wire.Bytes{Data: p[off:min(len(p), off+64<<10)]}); err != nil {
			return off, err
		}
	}
	return len(p), nil
}
