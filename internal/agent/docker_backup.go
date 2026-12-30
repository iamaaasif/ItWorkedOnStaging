package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// A backup of a Docker app holds its folder with .env, its volumes, and a dump
// of each PostgreSQL, MySQL and MongoDB database in it. The files of a database that
// runs can't be copied safely, so its volume is left out.

var (
	pgSystem    = []string{"template0", "template1"}
	mysqlSystem = []string{"mysql", "sys", "performance_schema", "information_schema"}
	dockerDB    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)
)

func dockerExec(ctx context.Context, id string, in io.Reader, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", id}, args...)...)
	var t tailBuf
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &t
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New(first(t.last(), err.Error()))
	}
	return nil
}

// tailBuf keeps the end of what a program says.
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 8<<10 {
		t.b = slices.Clone(t.b[len(t.b)-4<<10:])
	}
	return len(p), nil
}
func (t *tailBuf) last() string {
	s := strings.TrimSpace(string(t.b))
	return s[strings.LastIndexByte(s, '\n')+1:]
}

// dbServer is a database that runs in a container.
type dbServer struct{ id, service, engine, user string }

// MySQL's images keep the root password in the container's own environment.
// The shell there reads it, so it never leaves the container.
const mysqlAuth = `export MYSQL_PWD="${MARIADB_ROOT_PASSWORD:-${MYSQL_ROOT_PASSWORD:-$(cat "${MARIADB_ROOT_PASSWORD_FILE:-${MYSQL_ROOT_PASSWORD_FILE:-/dev/null}}")}}"; `

func (d dbServer) sql(ctx context.Context, in io.Reader, out io.Writer) error {
	if d.engine == "pg" {
		return dockerExec(ctx, d.id, in, out, "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-U", d.user, "-d", "template1")
	}
	return dockerExec(ctx, d.id, in, out, "sh", "-c", mysqlAuth+`exec "$(command -v mariadb || command -v mysql)" -uroot -N -B`)
}

func (d dbServer) ask(ctx context.Context, q string) ([]string, error) {
	var out strings.Builder
	err := d.sql(ctx, strings.NewReader(q), &out)
	return strings.Fields(out.String()), err
}

func (d dbServer) names(ctx context.Context) ([]string, error) {
	q, skip := "SELECT datname FROM pg_database WHERE datallowconn;", pgSystem
	if d.engine == "mysql" {
		q, skip = "SHOW DATABASES;", mysqlSystem
	}
	l, err := d.ask(ctx, q)
	l = slices.DeleteFunc(l, func(n string) bool { return slices.Contains(skip, n) })
	if i := slices.IndexFunc(l, func(n string) bool { return !dockerDB.MatchString(n) }); i >= 0 && err == nil {
		return nil, fmt.Errorf("the database name %q can't be backed up", l[i])
	}
	return l, err
}

func dbServers(ctx context.Context, project string) ([]dbServer, error) {
	l, err := containers(ctx, project)
	if err != nil {
		return nil, err
	}
	l = slices.DeleteFunc(l, func(c container) bool { return dbEngine(c) == "" })
	in, err := inspect(ctx, l)
	if err != nil {
		return nil, err
	}
	out := []dbServer{}
	for i, c := range l {
		if !wire.ValidService(c.service()) {
			continue
		}
		if c.State != "running" {
			return nil, fmt.Errorf("the database in %s doesn't run, so it can't be backed up", c.name())
		}
		out = append(out, dbServer{c.ID, c.service(), dbEngine(c), first(in[i].env("POSTGRES_USER"), "postgres")})
	}
	return out, nil
}

func (d dbServer) dump(ctx context.Context, dir string, line func(string)) ([]string, error) {
	names, err := d.names(ctx)
	if err != nil {
		return nil, err
	}
	write := func(name string, args ...string) error {
		f, err := os.OpenFile(filepath.Join(dir, d.service+"."+name+".sql"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		err = errors.Join(dockerExec(ctx, d.id, nil, f, args...), f.Close())
		if in, e := os.Stat(f.Name()); err == nil && e == nil && name != "+roles" {
			line(fmt.Sprintf("Dumped %s from %s, %.1f MB", name, d.service, float64(in.Size())/(1<<20)))
		}
		return err
	}
	if d.engine == "pg" {
		if err := write("+roles", "pg_dumpall", "-U", d.user, "--roles-only"); err != nil {
			return nil, err
		}
	}
	for _, n := range names {
		args := []string{"pg_dump", "-U", d.user, "--create", "--", n}
		if d.engine == "mysql" {
			args = []string{"sh", "-c", mysqlAuth + `exec "$(command -v mariadb-dump || command -v mysqldump)" -uroot --single-transaction --quick --routines --events --triggers --add-drop-database --databases "$0"`, n}
		}
		if err := write(n, args...); err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
	}
	return names, nil
}

// ready waits for a database that has just been started. Over TCP, because the
// images run a private one without it while they set up a new volume.
func (d dbServer) ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for {
		args := []string{"pg_isready", "-h", "127.0.0.1", "-U", d.user}
		if d.engine == "mysql" {
			args = []string{"sh", "-c", mysqlAuth + `exec "$(command -v mariadb-admin || command -v mysqladmin)" -uroot -h127.0.0.1 --protocol=tcp ping`}
		}
		err := dockerExec(ctx, d.id, nil, io.Discard, args...)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the database in %s didn't start: %w", d.service, err)
		case <-time.After(time.Second):
		}
	}
}

func (d dbServer) load(ctx context.Context, dir string, names []string) error {
	open := func(name string, fn func(*os.File) error) error {
		f, err := os.Open(filepath.Join(dir, d.service+"."+name+".sql"))
		if err != nil {
			return err
		}
		defer f.Close()
		return fn(f)
	}
	if d.engine == "mysql" {
		for _, n := range names {
			if err := open(n, func(f *os.File) error { return d.sql(ctx, f, io.Discard) }); err != nil {
				return fmt.Errorf("%s: %w", n, err)
			}
		}
		return nil
	}
	// Roles that exist keep their password; only missing ones are made.
	have, err := d.ask(ctx, "SELECT rolname FROM pg_roles;")
	if err != nil {
		return err
	}
	if err := open("+roles", func(f *os.File) error {
		b, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		return d.sql(ctx, strings.NewReader(missingRoles(string(b), have)), io.Discard)
	}); err != nil {
		return err
	}
	now, err := d.names(ctx)
	if err != nil {
		return err
	}
	for _, n := range names {
		aside, had := n[:min(len(n), 50)]+"_iwos_old", slices.Contains(now, n)
		quote := func(s string) string { return `"` + s + `"` }
		if had { // it waits under another name until the new one is complete
			if err := d.sql(ctx, strings.NewReader("DROP DATABASE IF EXISTS "+quote(aside)+";\nSELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname='"+n+"';\nALTER DATABASE "+quote(n)+" RENAME TO "+quote(aside)+";"), io.Discard); err != nil {
				return fmt.Errorf("%s: %w", n, err)
			}
		}
		if err := open(n, func(f *os.File) error { return d.sql(ctx, f, io.Discard) }); err != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			undo := "DROP DATABASE IF EXISTS " + quote(n) + " WITH (FORCE);\n"
			if had {
				undo += "ALTER DATABASE " + quote(aside) + " RENAME TO " + quote(n) + ";"
			}
			return errors.Join(fmt.Errorf("%s: %w", n, err), d.sql(ctx, strings.NewReader(undo), io.Discard))
		}
		if had {
			if err := d.sql(ctx, strings.NewReader("DROP DATABASE "+quote(aside)+" WITH (FORCE);"), io.Discard); err != nil {
				return err
			}
		}
	}
	return nil
}

var roleLine = regexp.MustCompile(`^(?:CREATE|ALTER) ROLE ("(?:[^"]|"")+"|[^ ;]+)`)

// missingRoles takes the statements about roles that a server already has out
// of a dump.
func missingRoles(dump string, have []string) string {
	var b strings.Builder
	for l := range strings.Lines(dump) {
		if m := roleLine.FindStringSubmatch(l); m != nil && slices.Contains(have, strings.ReplaceAll(strings.Trim(m[1], `"`), `""`, `"`)) {
			continue
		}
		if strings.HasPrefix(l, "GRANT ") { // memberships; repeating one is only a notice, but its grantor may not fit
			continue
		}
		b.WriteString(l)
	}
	return b.String()
}

// ownFolder says whether a folder is the app's alone. Someone's home isn't, so
// then only the compose files and .env are kept.
func ownFolder(dir string) bool {
	return strings.Count(dir, "/") >= 2 && filepath.Dir(dir) != "/home" && !inside("/root", filepath.Dir(dir)) && dir != "/root" && !slices.Contains([]string{"/usr/local", "/var/lib", "/var/www", "/srv/iwos"}, dir)
}

func (a *Agent) dockerBackup(ctx context.Context, b wire.DockerBackup, emit func(any) error) (*wire.DockerBackupResult, error) {
	s := b.Spec
	unlock, err := a.dockerBegin(s)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rs, err := a.restic(ctx, b.Repo)
	if err != nil {
		return nil, err
	}
	if err := timed(emit, "Destination", func(func(string)) error { return rs.Open(ctx) }); err != nil {
		return nil, err
	}
	vars, _, err := nowRunning(ctx, s)
	if err != nil {
		return nil, err
	}
	s.Vars = slices.DeleteFunc(slices.Clone(vars), func(v wire.EnvVar) bool { return v.Key == s.VersionVar })
	res := &wire.DockerBackupResult{Detail: wire.DockerDetail{Spec: s, Version: value(vars, s.VersionVar), Volumes: []wire.DockerVolume{}, DBs: []wire.DockerDBDump{}}}
	dumps := filepath.Join(a.dockerState(s.Project), "backup")
	if err := errors.Join(os.RemoveAll(dumps), os.Mkdir(dumps, 0o700)); err != nil {
		return nil, err
	}
	defer os.RemoveAll(dumps)
	dbs, err := dbServers(ctx, s.Project)
	if err != nil {
		return nil, err
	}
	if len(dbs) > 0 {
		if err := timed(emit, "Database", func(line func(string)) error {
			for _, d := range dbs {
				names, err := d.dump(ctx, dumps, line)
				if err != nil {
					return err
				}
				res.Detail.DBs = append(res.Detail.DBs, wire.DockerDBDump{Service: d.service, Engine: d.engine, Names: names})
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	dumped := map[string]bool{} // containers of MongoDB
	if l, err := dbContainers(ctx, s.Project); err != nil {
		return nil, err
	} else if l = slices.DeleteFunc(l, func(p *dbPlace) bool { return p.engine != "mongo" || !wire.ValidService(p.service) }); len(l) > 0 {
		if err := timed(emit, "MongoDB", func(line func(string)) error {
			for _, p := range l {
				names, err := p.dumpMongo(ctx, filepath.Join(dumps, p.service+".mongo"), line)
				if errors.As(err, &errLocked{}) {
					line("Warning: the agent can't log in to MongoDB in " + p.name + ", so its files are copied while it runs. Back it up on its Databases panel with a login as well")
					continue
				}
				if err != nil {
					return err
				}
				dumped[p.c.ID] = true
				res.Detail.DBs = append(res.Detail.DBs, wire.DockerDBDump{Service: p.service, Engine: "mongo", Names: names})
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := timed(emit, "Upload", func(line func(string)) error {
		paths := []string{dumps}
		if ownFolder(s.Dir) {
			paths = append(paths, s.Dir)
		} else {
			line(s.Dir + " holds more than this app, so only its compose files and .env are kept")
			paths = append(paths, s.Files...)
			if exists(s.EnvFile()) {
				paths = append(paths, s.EnvFile())
			}
		}
		l, err := containers(ctx, s.Project)
		if err != nil {
			return err
		}
		vols, err := volumes(ctx, s.Project)
		if err != nil {
			return err
		}
		for _, v := range vols {
			if slices.ContainsFunc(l, func(c container) bool {
				return (dbEngine(c) != "" || dumped[c.ID]) && slices.ContainsFunc(c.Mounts, func(m dockerMount) bool { return m.Name == v.Name })
			}) {
				continue // its content is in the dumps
			}
			if v.Driver != "local" || !exists(v.Mountpoint) {
				line("Warning: the volume " + v.Name + " isn't on this server's disk, so it isn't in the backup")
				continue
			}
			paths = append(paths, v.Mountpoint)
			res.Detail.Volumes = append(res.Detail.Volumes, wire.DockerVolume{Name: v.Name, Path: v.Mountpoint})
		}
		seen := map[string]bool{}
		for _, c := range l {
			for _, m := range c.Mounts {
				if m.Type == "bind" && !inside(s.Dir, m.Source) && !seen[m.Source] {
					seen[m.Source] = true
					line("Not included, because it is outside the app's folder: " + m.Source)
				}
			}
		}
		snap, err := rs.Backup(ctx, "iwos", "docker-"+s.Project, paths, nil, line)
		if err == nil {
			res.New = *snap
		}
		return err
	}); err != nil {
		return nil, err
	}
	return res, timed(emit, "Clear old backups", func(line func(string)) error {
		left, err := rs.Prune(ctx, "docker-"+s.Project, b.Keep)
		if err != nil {
			line("Warning: " + err.Error())
			return nil
		}
		res.Left = left
		return nil
	})
}

// swapped is a volume whose old content waits next to the new.
type swapped struct{ live, old string }

func (a *Agent) dockerRestore(ctx context.Context, r wire.DockerRestore, emit func(any) error) error {
	s := r.Detail.Spec
	if err := s.Validate(); err != nil {
		return err
	}
	if !wire.ValidSnapshot(r.Snapshot) || !r.Files && !r.Data {
		return errors.New("bad restore request")
	}
	for _, v := range r.Detail.Volumes {
		if !wire.ValidService(v.Name) || !filepath.IsAbs(v.Path) || filepath.Clean(v.Path) != v.Path {
			return errors.New("bad volume name")
		}
	}
	for _, d := range r.Detail.DBs {
		if !wire.ValidService(d.Service) || !slices.Contains([]string{"pg", "mysql", "mongo"}, d.Engine) || slices.ContainsFunc(d.Names, func(n string) bool { return !dockerDB.MatchString(n) }) {
			return errors.New("bad database name")
		}
	}
	fresh := !exists(s.Files[0])
	if r.New && (!fresh || exists(s.Dir) && len(dirNames(s.Dir)) > 0) {
		return fmt.Errorf("%s is already in use on this server", s.Dir)
	}
	if fresh && !(r.Files && r.Data) {
		return errors.New("the app isn't on this server, so restore all of it")
	}
	if fresh && !hasCompose(ctx) {
		return errors.New("Docker with Compose isn't installed on this server")
	}
	unlock, err := a.lock("docker/" + s.Project)
	if err != nil {
		return err
	}
	defer unlock()
	state := a.dockerState(s.Project)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	if fresh {
		if l, err := containers(ctx, s.Project); err != nil {
			return err
		} else if len(l) > 0 {
			return fmt.Errorf("another Docker app named %s runs on this server", s.Project)
		}
	}
	rs, err := a.restic(ctx, r.Repo)
	if err != nil {
		return err
	}
	vars := s.Vars
	if s.VersionVar != "" && r.Detail.Version != "" {
		vars = merge(vars, map[string]string{s.VersionVar: r.Detail.Version})
	}
	if !fresh && !r.Files { // the version that runs now goes on with the older data
		if now, _, err := nowRunning(ctx, s); err != nil {
			return err
		} else if s.VersionVar == "" || value(now, s.VersionVar) != "" {
			vars = now
		}
	}

	// Everything is fetched before anything stops.
	work, err := os.MkdirTemp(state, "restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	get := func(from, to string) error {
		_, err := rs.Output(ctx, "restore", "--quiet", r.Snapshot+":"+from, "--target", to)
		return err
	}
	if err := timed(emit, "Download", func(line func(string)) error {
		if r.Data {
			if err := get(filepath.Join(state, "backup"), work+"/dumps"); err != nil {
				return err
			}
		}
		if r.Files {
			if ownFolder(s.Dir) {
				return get(s.Dir, work+"/folder")
			}
			_, err := rs.Output(ctx, "restore", "--quiet", r.Snapshot, "--target", work+"/loose", "--include", s.Dir)
			return errors.Join(err, os.Rename(work+"/loose"+s.Dir, work+"/folder"))
		}
		return nil
	}); err != nil {
		return err
	}

	// What it takes to undo this by hand or below.
	keep := map[string]string{}
	for _, f := range append(slices.Clone(s.Files), s.EnvFile()) {
		if exists(f) {
			keep[f] = readFile(f)
		}
	}
	old, _, _ := nowRunning(ctx, s)
	var swaps []swapped
	if !fresh {
		if err := timed(emit, "Stop", func(line func(string)) error {
			return said(ctx, line, compose(ctx, s.DockerRef, first2(old, vars), "stop"))
		}); err != nil {
			return err
		}
	}
	err = func() error {
		if r.Files {
			if err := timed(emit, "Files", func(line func(string)) error { return putFolder(ctx, work+"/folder", s.Dir) }); err != nil {
				return err
			}
		}
		if !r.Data {
			return nil
		}
		return timed(emit, "Volumes and databases", func(line func(string)) error {
			if fresh { // makes the volumes, still empty
				if err := said(ctx, line, compose(ctx, s.DockerRef, vars, "create", "--no-build")); err != nil {
					return err
				}
			}
			have, err := volumes(ctx, s.Project)
			if err != nil {
				return err
			}
			for _, vol := range r.Detail.Volumes {
				i := slices.IndexFunc(have, func(v volume) bool { return v.Name == vol.Name })
				if i < 0 {
					line("Warning: the volume " + vol.Name + " isn't in the compose file any more, so it is left out")
					continue
				}
				sw, err := swapVolume(have[i].Mountpoint, func(to string) error { return get(vol.Path, to) })
				if err != nil {
					return fmt.Errorf("%s: %w", vol.Name, err)
				}
				swaps = append(swaps, sw)
				line("Put back the volume " + vol.Name)
			}
			for _, d := range r.Detail.DBs {
				if err := said(ctx, func(string) {}, compose(ctx, s.DockerRef, vars, "up", "--detach", "--no-build", d.Service)); err != nil {
					return err
				}
				l, err := targets(ctx, s.Project, d.Service)
				if err != nil {
					return err
				}
				in, err := inspect(ctx, l[:1])
				if err != nil {
					return err
				}
				if d.Engine == "mongo" {
					if err := loadMongos(ctx, s.Project, d, work+"/dumps/"+d.Service+".mongo", line); err != nil {
						return err
					}
					continue
				}
				db := dbServer{l[0].ID, d.Service, d.Engine, first(in[0].env("POSTGRES_USER"), "postgres")}
				if err := db.ready(ctx); err != nil {
					return err
				}
				if err := db.load(ctx, work+"/dumps", d.Names); err != nil {
					return err
				}
				line("Loaded " + strings.Join(d.Names, ", ") + " into " + d.Service)
			}
			return nil
		})
	}()
	if err == nil {
		err = a.dockerUp(ctx, s, vars, nil, emit, "Start")
	}
	if err == nil {
		for _, w := range swaps {
			os.RemoveAll(w.old)
		}
		if r.Files && s.VersionVar != "" && r.Detail.Version != "" {
			return a.addDockerHistory(s.Project, wire.DockerRelease{Version: r.Detail.Version, Vars: s.Vars, At: time.Now().Unix()})
		}
		return nil
	}
	if fresh {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(s.HealthSecs)*time.Second+5*time.Minute)
	defer cancel()
	_ = said(ctx, func(string) {}, compose(ctx, s.DockerRef, vars, "stop"))
	var undo error
	for _, w := range swaps {
		undo = errors.Join(undo, os.RemoveAll(w.live), os.Rename(w.old, w.live))
	}
	for f, text := range keep {
		undo = errors.Join(undo, replaceFile(f, text))
	}
	if undo = errors.Join(undo, a.dockerUp(ctx, s, first2(old, vars), nil, emit, "Go back")); undo != nil {
		return fmt.Errorf("%w. Going back didn't work either: %w", err, undo)
	}
	return fmt.Errorf("%w. The app runs as it did before. Databases that were loaded already stay loaded; the backup made just before this has them as they were", err)
}

func first2(a, b []wire.EnvVar) []wire.EnvVar {
	if len(a) > 0 {
		return a
	}
	return b
}

func dirNames(dir string) []os.DirEntry { l, _ := os.ReadDir(dir); return l }

// putFolder copies files over what is there. Files that came later stay.
func putFolder(ctx context.Context, from, to string) error {
	if !exists(to) {
		if err := os.MkdirAll(to, 0o700); err != nil {
			return err
		}
	}
	uid, gid, _, _ := ownerOf(to)
	in, err := os.Stat(to)
	if err != nil {
		return err
	}
	if _, err := run(ctx, "cp", "-a", "--remove-destination", from+"/.", to+"/"); err != nil {
		return err
	}
	return errors.Join(os.Chmod(to, in.Mode().Perm()), os.Chown(to, uid, gid)) // the copy's top folder has restic's mode
}

// swapVolume fills a new folder and puts it in the place of a volume's.
func swapVolume(live string, fill func(to string) error) (swapped, error) {
	next, old := live+".iwos-new", live+".iwos-old"
	if err := errors.Join(os.RemoveAll(next), os.RemoveAll(old)); err != nil {
		return swapped{}, err
	}
	if err := fill(next); err != nil {
		return swapped{}, errors.Join(err, os.RemoveAll(next))
	}
	in, err := os.Stat(live)
	if err != nil {
		return swapped{}, err
	}
	st := in.Sys().(*syscall.Stat_t)
	if err := errors.Join(os.Chown(next, int(st.Uid), int(st.Gid)), os.Chmod(next, in.Mode()), os.Rename(live, old)); err != nil {
		return swapped{}, err
	}
	if err := os.Rename(next, live); err != nil {
		return swapped{}, errors.Join(err, os.Rename(old, live))
	}
	return swapped{live, old}, nil
}
