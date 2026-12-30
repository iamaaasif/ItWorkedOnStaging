package agent

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lib/pq"
	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// A backup of one database, wherever it runs. PostgreSQL, MySQL and MariaDB
// are dumped with their own programs, from the container or the server that
// the database is on. MongoDB is read here, into the files that mongodump
// makes, because its tools often aren't installed.

const nobody = 65534

func (a *Agent) ownDumps() string { return filepath.Join(a.StateDir, "db-backup") }

// dumped is kept next to a dump: what it takes to make the database anew.
type dumped struct {
	Engine  string       `json:"engine"`
	Name    string       `json:"name"`
	Charset string       `json:"charset,omitempty"`
	Collate string       `json:"collate,omitempty"`
	Roles   []dumpedRole `json:"roles,omitempty"`
}

type dumpedRole struct {
	Name     string `json:"name"`
	Login    bool   `json:"login"`
	Password string `json:"password"` // its hash
}

// dbTool runs a database's own programs with a login that has worked.
type dbTool struct {
	place *dbPlace
	way   dbWay
}

// cmd prepares the first program of names that is there. Passwords go in the
// environment, where other users can't see them.
func (t dbTool) cmd(ctx context.Context, names []string, args ...string) (*exec.Cmd, error) {
	l := t.way.login
	var flags []string
	if t.place.engine == "pg" {
		flags = []string{"-U", l.User}
	} else {
		flags = []string{"-u" + l.User}
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C.UTF-8", "HOME=/nonexistent"}
	secret := []string{}
	if l.Password != "" {
		secret = append(secret, map[string]string{"pg": "PGPASSWORD", "mysql": "MYSQL_PWD"}[t.place.engine]+"="+l.Password)
	}
	if id := t.place.c.ID; id != "" {
		run := []string{"exec", "-i"}
		for _, s := range secret { // without a value, so that Docker takes it from its own environment
			k, _, _ := strings.Cut(s, "=")
			run = append(run, "-e", k)
		}
		run = append(run, id, "sh", "-c", `p=$(command -v "$1" || command -v "$2") || { echo "the container has no $1" >&2; exit 1; }; shift 2; exec "$p" "$@"`, "sh", names[0], names[len(names)-1])
		cmd := exec.CommandContext(ctx, "docker", append(append(run, flags...), args...)...)
		cmd.Env = append(os.Environ(), secret...)
		return cmd, nil
	}
	prog, uid := "", 0
	d := t.way.d
	if t.place.engine == "pg" {
		// Debian's own wrapper goes by the user's settings, so the newest is
		// called directly. A psql script can run commands: never as root.
		l, _ := filepath.Glob("/usr/lib/postgresql/*/bin/" + names[0])
		best := 0
		for _, p := range l {
			if v, _ := strconv.Atoi(filepath.Base(filepath.Dir(filepath.Dir(p)))); v > best {
				best, prog = v, p
			}
		}
		uid = nobody
		if d.as != 0 {
			uid = d.as
		}
		if len(d.paths) > 0 {
			flags = append(flags, "-h", filepath.Dir(d.paths[0]), "-p", strings.TrimPrefix(filepath.Base(d.paths[0]), ".s.PGSQL."))
		} else {
			host, port, _ := strings.Cut(d.tcp, ":")
			flags = append(flags, "-h", host, "-p", port)
		}
	} else {
		flags = append([]string{"--no-defaults"}, append(flags, "--protocol=socket", "--socket="+d.paths[0])...)
	}
	for _, n := range names {
		if prog == "" {
			prog, _ = exec.LookPath(n)
		}
	}
	if prog == "" {
		return nil, fmt.Errorf("%s isn't installed on this server", names[0])
	}
	cmd := exec.CommandContext(ctx, prog, append(flags, args...)...)
	cmd.Env, cmd.Dir = append(env, secret...), "/"
	if uid != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}}
	}
	return cmd, nil
}

func (t dbTool) run(ctx context.Context, in io.Reader, out io.Writer, names []string, args ...string) error {
	cmd, err := t.cmd(ctx, names, args...)
	if err != nil {
		return err
	}
	var said tailBuf
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &said
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New(first(said.last(), err.Error()))
	}
	return nil
}

var (
	mysqlClient = []string{"mariadb", "mysql"}
	mysqlDumper = []string{"mariadb-dump", "mysqldump"}
)

// feed runs SQL from in. For MySQL the script can't run commands of the client.
func (t dbTool) feed(ctx context.Context, name string, in io.Reader) error {
	if t.place.engine == "pg" {
		return t.run(ctx, in, io.Discard, []string{"psql"}, "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", conninfo(name))
	}
	return t.run(ctx, in, io.Discard, mysqlClient, "--binary-mode", "--default-character-set=utf8mb4", "--", name)
}

// conninfo names a database in a way that can't be read as anything else.
func conninfo(name string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name) + "'"
}

func pgQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func myQuote(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// start is a database to be in while others are made and removed.
func (p *dbPlace) start(name string, own *wire.DBLogin) string {
	switch {
	case p.engine != "pg":
		return "information_schema"
	case own != nil && own.Source != "" && own.Source != name:
		return own.Source
	case name == "postgres":
		return "template1"
	}
	return "postgres"
}

func room(dir string, need int64) error {
	var s unix.Statfs_t
	if err := unix.Statfs(dir, &s); err != nil {
		return err
	}
	if free := int64(s.Bavail) * s.Bsize; free < need+need/4+(300<<20) {
		return fmt.Errorf("this needs about %d MB of free disk space, and the server has %d MB", (need+need/4)>>20+300, free>>20)
	}
	return nil
}

// dumpInto writes a database to files in dir.
func (p *dbPlace) dumpInto(ctx context.Context, r wire.DockerDBRef, dir string, line func(string)) (version string, err error) {
	if !wire.PlainDB(r.Name) {
		return "", errors.New("the name of this database has characters that a backup can't handle")
	}
	s, err := p.open(ctx, first(map[string]string{"mysql": "information_schema"}[p.engine], r.Name), r.Login, false, math.MaxInt64)
	if err != nil {
		return "", err
	}
	defer s.done()
	defer context.AfterFunc(ctx, s.done)()
	meta := dumped{Engine: p.engine, Name: r.Name}
	if p.engine == "mongo" {
		if version, err = s.mongo.dump(ctx, r.Name, dir, line); err != nil {
			return "", err
		}
	} else if version, err = p.dumpSQL(ctx, s, &meta, filepath.Join(dir, "dump.sql")); err != nil {
		return "", err
	}
	b, _ := json.Marshal(meta)
	return version, os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600)
}

func (p *dbPlace) dumpSQL(ctx context.Context, s *dbSession, meta *dumped, file string) (version string, err error) {
	var size int64
	names, args := []string{"pg_dump"}, []string{"--create", "-d", conninfo(meta.Name)}
	if p.engine == "pg" {
		if err := s.sql.QueryRowContext(ctx, "SELECT current_setting('server_version'), pg_database_size(current_database())").Scan(&version, &size); err != nil {
			return "", err
		}
		if meta.Roles, err = rolesOf(ctx, s.sql); err != nil {
			return "", err
		}
	} else {
		if err := s.sql.QueryRowContext(ctx, "SELECT version(), default_character_set_name, default_collation_name, coalesce((SELECT sum(data_length) FROM information_schema.tables WHERE table_schema=schema_name),0) FROM information_schema.schemata WHERE schema_name=?", meta.Name).Scan(&version, &meta.Charset, &meta.Collate, &size); err != nil {
			return "", err
		}
		names, args = mysqlDumper, []string{"--single-transaction", "--quick", "--routines", "--events", "--triggers", "--hex-blob", "--no-tablespaces", "--default-character-set=utf8mb4"}
		if !strings.Contains(version, "MariaDB") { // a setting of the whole server, which a restore couldn't set
			args = append(args, "--set-gtid-purged=OFF")
		}
		args = append(args, "--", meta.Name)
	}
	if err := room(filepath.Dir(file), size); err != nil {
		return "", err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	return version, errors.Join(dbTool{p, s.way}.run(ctx, nil, f, names, args...), f.Close())
}

// rolesOf are the roles that own something in this database or have rights in
// it. Only an administrator sees their password hashes.
func rolesOf(ctx context.Context, c *sql.Conn) ([]dumpedRole, error) {
	const used = ` WHERE r.rolname !~ '^pg_' AND r.oid IN (
		SELECT refobjid FROM pg_shdepend WHERE refclassid='pg_authid'::regclass AND (dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
			OR classid='pg_database'::regclass AND objid=(SELECT oid FROM pg_database WHERE datname=current_database()))
		UNION SELECT datdba FROM pg_database WHERE datname=current_database()
		UNION SELECT relowner FROM pg_class UNION SELECT nspowner FROM pg_namespace) ORDER BY 1`
	rows, err := c.QueryContext(ctx, "SELECT r.rolname, r.rolcanlogin, coalesce(r.rolpassword,'') FROM pg_authid r"+used)
	if err != nil {
		if rows, err = c.QueryContext(ctx, "SELECT r.rolname, r.rolcanlogin, '' FROM pg_roles r"+used); err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	var out []dumpedRole
	for rows.Next() {
		var r dumpedRole
		if err := rows.Scan(&r.Name, &r.Login, &r.Password); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (a *Agent) dbSave(ctx context.Context, b wire.DBSave, emit func(any) error) (*wire.DBSaved, error) {
	unlock, err := a.lock("a database backup")
	if err != nil {
		return nil, errors.New("another database is being backed up or restored on this server")
	}
	defer unlock()
	p, err := findPlace(ctx, b.On)
	if err != nil {
		return nil, err
	}
	rs, err := a.restic(ctx, b.Repo)
	if err != nil {
		return nil, err
	}
	if err := timed(emit, "Destination", func(func(string)) error { return rs.Open(ctx) }); err != nil {
		return nil, err
	}
	dir := a.ownDumps()
	if err := errors.Join(os.RemoveAll(dir), os.MkdirAll(dir, 0o700)); err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	res := &wire.DBSaved{Engine: p.engine}
	if err := timed(emit, "Database", func(line func(string)) error {
		if res.Version, err = p.dumpInto(ctx, b.On, dir, line); err != nil {
			return err
		}
		line(fmt.Sprintf("Dumped %s, %.1f MB", b.On.Name, float64(treeSize(dir))/(1<<20)))
		return nil
	}); err != nil {
		return nil, err
	}
	if err := timed(emit, "Upload", func(line func(string)) error {
		snap, err := rs.Backup(ctx, "iwos", "db", []string{dir}, nil, line)
		if err == nil {
			res.New = *snap
		}
		return err
	}); err != nil {
		return nil, err
	}
	return res, timed(emit, "Clear old backups", func(line func(string)) error {
		left, err := rs.Prune(ctx, "db", b.Keep)
		if err != nil {
			line("Warning: " + err.Error())
			return nil
		}
		res.Left = left
		return nil
	})
}

func treeSize(dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil {
			if in, err := d.Info(); err == nil && in.Mode().IsRegular() {
				n += in.Size()
			}
		}
		return nil
	})
	return n
}

func (a *Agent) dbLoad(ctx context.Context, r wire.DBLoad, emit func(any) error) error {
	if err := r.Validate(); err != nil {
		return err
	}
	unlock, err := a.lock("a database backup")
	if err != nil {
		return errors.New("another database is being backed up or restored on this server")
	}
	defer unlock()
	p, err := findPlace(ctx, r.On)
	if err != nil {
		return err
	}
	if p.engine != r.Engine {
		return errors.New("this backup is of another kind of database")
	}
	work, err := os.MkdirTemp(a.StateDir, "db-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	var meta dumped
	fetch := func(repo wire.Repo, snapshot, to string) error {
		rs, err := a.restic(ctx, repo)
		if err != nil {
			return err
		}
		b, err := rs.Output(ctx, "stats", "--json", "--no-lock", snapshot)
		var size struct {
			Total int64 `json:"total_size"`
		}
		if err == nil {
			err = json.Unmarshal(b, &size)
		}
		if err != nil {
			return err
		}
		if err := room(a.StateDir, 2*size.Total); err != nil { // the files, and the new database next to the old
			return err
		}
		if _, err = rs.Output(ctx, "restore", "--quiet", "--no-lock", snapshot+":"+a.ownDumps(), "--target", to); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(readFile(to+"/meta.json")), &meta); err != nil || meta.Engine != p.engine {
			return errors.New("the backup has no database of this kind in it")
		}
		return nil
	}
	if err := timed(emit, "Download", func(func(string)) error { return fetch(r.Repo, r.Snapshot, work+"/new") }); err != nil {
		return err
	}
	return timed(emit, "Database", func(line func(string)) error {
		s, err := p.open(ctx, p.start(r.On.Name, r.On.Login), r.On.Login, true, math.MaxInt64)
		if err != nil {
			return err
		}
		defer s.done()
		defer context.AfterFunc(ctx, s.done)()
		var have bool
		if p.engine == "mongo" {
			have, err = s.mongo.has(ctx, r.On.Name)
		} else {
			q := "SELECT count(*)>0 FROM information_schema.schemata WHERE schema_name=?"
			if p.engine == "pg" {
				q = "SELECT count(*)>0 FROM pg_database WHERE datname=$1"
			}
			err = s.sql.QueryRowContext(ctx, q, r.On.Name).Scan(&have)
		}
		if err != nil {
			return err
		}
		if have != r.Over && (have || p.engine != "mongo") { // MongoDB drops a database with its last collection
			if have {
				return fmt.Errorf("there is already a database named %s", r.On.Name)
			}
			return fmt.Errorf("the database %s isn't there any more; restore the backup as a new one", r.On.Name)
		}
		t := dbTool{p, s.way}
		switch p.engine {
		case "mongo":
			return s.mongo.load(ctx, r.On.Name, work+"/new", r.Over, line)
		case "pg":
			return t.loadPG(ctx, s.sql, r, &meta, work+"/new/dump.sql", line)
		}
		var undo func(context.Context) error
		if r.Over && r.Undo != nil {
			undo = func(ctx context.Context) error {
				if err := fetch(r.Undo.Repo, r.Undo.Snapshot, work+"/old"); err != nil {
					return err
				}
				return t.loadMySQL(ctx, s.sql, r.On.Name, &meta, work+"/old/dump.sql")
			}
		}
		return t.putMySQL(ctx, s.sql, r, &meta, work+"/new/dump.sql", undo, line)
	})
}

func exec1(ctx context.Context, c *sql.Conn, statements ...string) error {
	for _, q := range statements {
		if _, err := c.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// later gives a clean-up its own time, also when the request was cancelled.
func later(ctx context.Context) (context.Context, func()) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

// headOf splits a dump made with --create into the part that makes the
// database, here under another name, and the rest. In between the dump
// connects to it, twice when the database has settings of its own.
func headOf(f *os.File, from, to string) (head string, rest io.Reader, err error) {
	r := bufio.NewReaderSize(f, 1<<20)
	name := regexp.MustCompile(`(?m)(\bDATABASE )(?:` + regexp.QuoteMeta(pgQuote(from)) + `|` + regexp.QuoteMeta(from) + `)([ ;])`)
	var before, after strings.Builder
	found := false
	for n := 0; n < 5000 && before.Len()+after.Len() < 4<<20; n++ {
		l, err := r.ReadString('\n')
		if strings.HasPrefix(l, connect) {
			before.WriteString(after.String())
			after.Reset()
			found = true
			continue
		}
		if found {
			after.WriteString(l)
		} else {
			before.WriteString(l)
		}
		if err != nil || found && (strings.HasPrefix(l, "CREATE ") || strings.HasPrefix(l, "COPY ")) {
			break
		}
	}
	if !found {
		return "", nil, errors.New("this isn't a complete PostgreSQL dump")
	}
	head = name.ReplaceAllString(before.String(), "${1}"+strings.ReplaceAll(pgQuote(to), "$", "$$")+"${2}")
	return head, io.MultiReader(strings.NewReader(after.String()), &stays{r: r, start: true}), nil
}

const connect = `\connect `

// stays passes a dump on, unless that would go to another database.
type stays struct {
	r     *bufio.Reader
	left  []byte
	start bool // of a line
}

func (s *stays) Read(p []byte) (int, error) {
	if len(s.left) == 0 {
		b, err := s.r.ReadSlice('\n')
		if len(b) == 0 {
			return 0, err
		}
		if s.start && bytes.HasPrefix(b, []byte(connect)) {
			return 0, errors.New("the dump changes to another database, so it isn't loaded")
		}
		s.left, s.start = b, b[len(b)-1] == '\n'
	}
	n := copy(p, s.left)
	s.left = s.left[n:]
	return n, nil
}

// loadPG fills a new database first. Only when that is complete does it take
// the place of the old one, which takes a moment.
func (t dbTool) loadPG(ctx context.Context, c *sql.Conn, r wire.DBLoad, meta *dumped, file string, line func(string)) (err error) {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	live, fresh := r.On.Name, r.On.Name
	if r.Over {
		fresh = "iwos_new_" + randomHex(4)
	}
	head, body, err := headOf(f, meta.Name, fresh)
	if err != nil {
		return err
	}
	for _, role := range meta.Roles {
		var have bool
		if err := c.QueryRowContext(ctx, "SELECT count(*)>0 FROM pg_roles WHERE rolname=$1", role.Name).Scan(&have); err != nil {
			return err
		}
		if have {
			continue
		}
		q := "CREATE ROLE " + pgQuote(role.Name)
		if role.Login {
			q += " LOGIN"
		}
		if role.Password != "" {
			q += " PASSWORD '" + strings.ReplaceAll(role.Password, "'", "''") + "'"
		}
		if err := exec1(ctx, c, q); err != nil {
			return fmt.Errorf("the user %s of this database can't be made here: %w", role.Name, err)
		}
		line("Made the user " + role.Name + ", which this database belongs to")
	}
	drop := func(n string) error {
		ctx, stop := later(ctx)
		defer stop()
		_, _ = c.ExecContext(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid<>pg_backend_pid()", n)
		return exec1(ctx, c, "DROP DATABASE IF EXISTS "+pgQuote(n))
	}
	home := t.place.start(live, r.On.Login)
	if err := t.feed(ctx, home, strings.NewReader(head)); err != nil {
		return errors.Join(err, drop(fresh))
	}
	if err := t.feed(ctx, fresh, body); err != nil {
		return errors.Join(err, drop(fresh))
	}
	line("Loaded the backup into a new database")
	if !r.Over {
		return nil
	}
	old := "iwos_old_" + randomHex(4)
	closed, moved := false, false
	err = func() error {
		// New connections are kept out, or a busy app would come back in between.
		if err := exec1(ctx, c, "ALTER DATABASE "+pgQuote(live)+" WITH ALLOW_CONNECTIONS false"); err != nil {
			return err
		}
		closed = true
		for i := 0; ; i++ {
			if _, err := c.ExecContext(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid<>pg_backend_pid()", live); err != nil {
				return err
			}
			err := exec1(ctx, c, "ALTER DATABASE "+pgQuote(live)+" RENAME TO "+pgQuote(old))
			if err == nil {
				break
			}
			if i == 20 || ctx.Err() != nil {
				return err
			}
			time.Sleep(250 * time.Millisecond)
		}
		moved = true
		return exec1(ctx, c, "ALTER DATABASE "+pgQuote(fresh)+" RENAME TO "+pgQuote(live))
	}()
	if err != nil {
		ctx, stop := later(ctx)
		defer stop()
		if moved {
			err = errors.Join(err, exec1(ctx, c, "ALTER DATABASE "+pgQuote(old)+" RENAME TO "+pgQuote(live)))
		}
		if closed {
			err = errors.Join(err, exec1(ctx, c, "ALTER DATABASE "+pgQuote(live)+" WITH ALLOW_CONNECTIONS true"))
		}
		return errors.Join(fmt.Errorf("the database is as it was: %w", err), drop(fresh))
	}
	line("It took the place of " + live)
	return drop(old)
}

func (t dbTool) loadMySQL(ctx context.Context, c *sql.Conn, name string, meta *dumped, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	word := regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	if !word.MatchString(meta.Charset) || !word.MatchString(meta.Collate) {
		return errors.New("bad character set in the backup")
	}
	if err := exec1(ctx, c, "CREATE DATABASE "+myQuote(name)+" CHARACTER SET "+meta.Charset+" COLLATE "+meta.Collate); err != nil {
		return err
	}
	return t.feed(ctx, name, f)
}

// putMySQL loads the backup under another name first, to see that it can be
// loaded at all. MySQL can't rename a database, so to take the place of the
// old one it's loaded a second time.
func (t dbTool) putMySQL(ctx context.Context, c *sql.Conn, r wire.DBLoad, meta *dumped, file string, undo func(context.Context) error, line func(string)) error {
	drop := func(n string) error {
		ctx, stop := later(ctx)
		defer stop()
		return exec1(ctx, c, "DROP DATABASE IF EXISTS "+myQuote(n))
	}
	name := r.On.Name
	if r.Over {
		name = "iwos_new_" + randomHex(4)
	}
	if err := t.loadMySQL(ctx, c, name, meta, file); err != nil {
		return errors.Join(err, drop(name))
	}
	line("Loaded the backup into a new database")
	if !r.Over {
		return nil
	}
	if err := drop(name); err != nil {
		return err
	}
	if err := drop(r.On.Name); err != nil {
		return fmt.Errorf("the database is as it was: %w", err)
	}
	err := t.loadMySQL(ctx, c, r.On.Name, meta, file)
	if err == nil {
		line("It took the place of " + r.On.Name)
		return nil
	}
	if undo == nil {
		return err
	}
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Hour)
	defer stop()
	if e := errors.Join(drop(r.On.Name), undo(ctx)); e != nil {
		return fmt.Errorf("%w. Putting back what was there didn't work either; it is in the backup made just before: %w", err, e)
	}
	return fmt.Errorf("%w. The database was put back as it was", err)
}

// dbWrite runs one statement for real, with the agent's own rights. Those can
// go further than one database, so it's stricter than for an app's own.
func dbWrite(ctx context.Context, q wire.DockerDBSQL) (*wire.DBResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	p, err := findPlace(ctx, q.On)
	if err != nil {
		return nil, err
	}
	if p.engine == "mongo" {
		return nil, errors.New("MongoDB doesn't speak SQL")
	}
	st, err := wire.OwnChange(p.engine, q.SQL)
	if err != nil {
		return nil, err
	}
	calls, err := wire.Calls(p.engine, q.SQL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTime)
	defer cancel()
	s, err := p.open(ctx, q.On.Name, q.On.Login, true, dockerReadMost)
	if err != nil {
		return nil, err
	}
	defer s.done()
	if err := staysIn(ctx, s.sql, p.engine, q, calls); err != nil {
		return nil, err
	}
	if p.engine == "pg" && q.On.Login == nil {
		if err := asOwner(ctx, s.sql, st.Tables); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	var r sql.Result
	if p.engine == "pg" { // a prepared statement can't hold a second one
		st, err := s.sql.PrepareContext(ctx, q.SQL)
		if err != nil {
			return nil, err
		}
		defer st.Close()
		r, err = st.ExecContext(ctx)
		if err != nil {
			return nil, err
		}
	} else if r, err = s.sql.ExecContext(ctx, q.SQL); err != nil {
		return nil, err
	}
	out := &wire.DBResult{Ms: time.Since(start).Milliseconds()}
	out.Changed, _ = r.RowsAffected()
	return out, nil
}

// staysIn refuses what reaches outside the database, because that isn't in the
// backup made before it.
func staysIn(ctx context.Context, c *sql.Conn, engine string, q wire.DockerDBSQL, calls []string) error {
	if engine == "pg" {
		var f string
		err := c.QueryRowContext(ctx, strings.Replace(sideEffects, "'random',", "'random','nextval','setval','currval','lastval',", 1), pq.Array(calls)).Scan(&f)
		if err == nil {
			return fmt.Errorf("%s() can do more than change this database, so it isn't run here", f)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	others := []string{"pg_catalog", "information_schema"}
	if engine == "mysql" {
		rows, err := c.QueryContext(ctx, "SHOW DATABASES")
		if err != nil {
			return err
		}
		defer rows.Close()
		others = []string{"mysql", "sys", "performance_schema"}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			if !strings.EqualFold(n, q.On.Name) {
				others = append(others, n)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, n := range wire.Qualifiers(engine, q.SQL) {
		if slices.ContainsFunc(others, func(o string) bool { return strings.EqualFold(o, n) }) {
			return fmt.Errorf("this reaches into %s, which isn't part of the backup of %s, so it isn't run here", n, q.On.Name)
		}
	}
	return nil
}

// asOwner takes on the role that owns the table, or else most tables. What is
// made then belongs to the app and not to the administrator.
func asOwner(ctx context.Context, c *sql.Conn, tables []string) error {
	name := ""
	if len(tables) > 0 {
		name = tables[0]
	}
	var owner string
	err := c.QueryRowContext(ctx, `SELECT coalesce((SELECT relowner FROM pg_class WHERE oid=to_regclass(nullif($1,''))::oid),
		(SELECT relowner FROM pg_class WHERE relkind IN ('r','p') AND relnamespace NOT IN ('pg_catalog'::regnamespace,'information_schema'::regnamespace) AND relnamespace::regnamespace::text !~ '^pg_toast' GROUP BY 1 ORDER BY count(*) DESC, 1 LIMIT 1),
		(SELECT datdba FROM pg_database WHERE datname=current_database()))::regrole::text`, name).Scan(&owner)
	if err != nil {
		return err
	}
	return exec1(ctx, c, "SET ROLE "+owner)
}
