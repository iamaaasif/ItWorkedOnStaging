package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// A database in a container is read over its own socket file, which the agent
// opens through the container's file system. Nothing is started in the
// container, no port is opened and no user is made, so this is fine on a
// watch-only server. One without Docker is read the same way, see host_db.go.

const (
	dockerReadTime = 10 * time.Second // for one statement
	dockerReadMost = 16 << 20         // bytes from the database for one request
)

// One request at a time, so that looking around never takes more than one
// connection and one core from the app.
var dockerReading = make(chan struct{}, 1)

// openInside opens a path the way the container sees it. A link in there can't
// lead out of it.
func openInside(pid int, path string, flags uint64) (*os.File, error) {
	if pid <= 0 {
		return nil, os.ErrNotExist
	}
	root, err := unix.Open(fmt.Sprintf("/proc/%d/root", pid), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	fd, err := unix.Openat2(root, path, &unix.OpenHow{Flags: flags | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// secret is a value from the container's environment, or from the file that
// NAME_FILE points to.
func (c inspected) secret(names ...string) string {
	for _, n := range names {
		if v := c.env(n); v != "" {
			return v
		}
		if p := c.env(n + "_FILE"); p != "" {
			if f, err := openInside(c.State.Pid, p, unix.O_RDONLY|unix.O_NONBLOCK); err == nil {
				b, _ := io.ReadAll(io.LimitReader(f, 4096))
				f.Close()
				return strings.TrimRight(string(b), "\r\n")
			}
		}
	}
	return ""
}

// insideDialer connects to a socket file the way a process sees it, or to a
// port of the server, and stops reading after most bytes.
type insideDialer struct {
	pid   int // 1 is the server itself
	paths []string
	as    int    // connects to the paths as this user of the server; 0 is root
	tcp   string // tried when no path answers, or first with a login of its own
	most  int64
	read  atomic.Int64
}

var errNoSocket = errors.New("the database doesn't answer")

func (d *insideDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	if d.as != 0 {
		for _, p := range d.paths {
			if c, err := dialAs(p, d.as); err == nil {
				return &countedConn{c, d}, nil
			}
		}
		return nil, errNoSocket
	}
	for _, p := range d.paths {
		f, err := openInside(d.pid, p, unix.O_PATH)
		if err != nil {
			continue
		}
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		f.Close()
		if err == nil {
			return &countedConn{c, d}, nil
		}
	}
	if d.tcp != "" {
		if c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", d.tcp); err == nil {
			return &countedConn{c, d}, nil
		}
	}
	return nil, errNoSocket
}
func (d *insideDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}
func (d *insideDialer) DialTimeout(network, addr string, t time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), t)
	defer cancel()
	return d.DialContext(ctx, network, addr)
}

type countedConn struct {
	net.Conn
	d *insideDialer
}

func (c *countedConn) Read(b []byte) (int, error) {
	if c.d.read.Load() > c.d.most {
		return 0, errors.New("too much data")
	}
	n, err := c.Conn.Read(b)
	c.d.read.Add(int64(n))
	return n, err
}

// dbPlace is a database server that can be looked into. The dialers and logins
// are tried in turn.
type dbPlace struct {
	name, service, engine string
	c                     container // empty without Docker
	ways                  []dbWay
}

type dbWay struct {
	d     *insideDialer
	login wire.DBLogin
}

// inside fills in how to reach a database in its container.
func (p *dbPlace) inside(ctx context.Context, own *wire.DBLogin) error {
	if p.c.State != "running" {
		return errors.New("the container doesn't run")
	}
	in, err := inspect(ctx, []container{p.c})
	if err != nil {
		return err
	}
	c := in[0]
	d := &insideDialer{pid: c.State.Pid}
	var logins []wire.DBLogin
	switch p.engine {
	case "pg":
		port := first(c.env("PGPORT"), "5432")
		d.paths = []string{"/var/run/postgresql/.s.PGSQL." + port, "/tmp/.s.PGSQL." + port}
		logins = append(logins, wire.DBLogin{User: first(c.secret("POSTGRES_USER"), "postgres"), Password: c.secret("POSTGRES_PASSWORD")})
	case "mongo":
		d.paths = []string{"/tmp/mongodb-27017.sock", "/opt/bitnami/mongodb/tmp/mongodb-27017.sock"}
		logins = append(logins, wire.DBLogin{User: c.secret("MONGO_INITDB_ROOT_USERNAME"), Password: c.secret("MONGO_INITDB_ROOT_PASSWORD")})
	default:
		d.paths = mysqlSockets
		logins = append(logins, wire.DBLogin{User: "root", Password: c.secret("MARIADB_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD")})
		if u := c.secret("MARIADB_USER", "MYSQL_USER"); u != "" { // root's password can be random, or changed since
			logins = append(logins, wire.DBLogin{User: u, Password: c.secret("MARIADB_PASSWORD", "MYSQL_PASSWORD")})
		}
	}
	if own != nil {
		logins = []wire.DBLogin{*own}
	}
	for _, l := range logins {
		p.ways = append(p.ways, dbWay{d, l})
	}
	return nil
}

var mysqlSockets = []string{"/run/mysqld/mysqld.sock", "/var/run/mysqld/mysqld.sock", "/var/lib/mysql/mysql.sock", "/tmp/mysql.sock"}

// openSQL logs in for one request. The session is read-only unless it is to
// write, and the limits in it hold even if the agent dies in the middle.
func openSQL(ctx context.Context, engine, name string, w dbWay, write bool) (*sql.Conn, func(), error) {
	d, limit, only, tool := w.d, dockerReadTime, []string{"SET default_transaction_read_only=on"}, "iwos (read only)"
	if engine != "pg" {
		only = []string{"SET SESSION TRANSACTION READ ONLY"}
	}
	if write {
		limit, only, tool = writeTime, nil, "iwos"
	}
	ms := limit.Milliseconds()
	open := func(db *sql.DB, must, may []string) (*sql.Conn, func(), error) {
		conn, err := db.Conn(ctx)
		for _, s := range must {
			if err == nil {
				_, err = conn.ExecContext(ctx, s)
			}
		}
		if err != nil {
			if conn != nil {
				conn.Close()
			}
			db.Close()
			return nil, nil, err
		}
		for _, s := range may {
			_, _ = conn.ExecContext(ctx, s)
		}
		return conn, func() { conn.Close(); db.Close() }, nil
	}
	if engine == "pg" {
		dsn := ""
		for _, kv := range [][2]string{{"host", "localhost"}, {"user", w.login.User}, {"password", w.login.Password}, {"dbname", name}, {"sslmode", "disable"}, {"application_name", tool}} {
			dsn += kv[0] + "='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(kv[1]) + "' "
		}
		conn, err := pq.NewConnector(dsn)
		if err != nil {
			return nil, nil, err
		}
		conn.Dialer(d)
		return open(sql.OpenDB(conn), append(only,
			fmt.Sprintf("SET statement_timeout=%d", ms),
			"SET lock_timeout=2000",
			"SET standard_conforming_strings=on", // as wire.CheckRead reads them
		), []string{"SET max_parallel_workers_per_gather=0", "SET temp_file_limit='256MB'"})
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = w.login.User, w.login.Password, "unix", "container", name
	cfg.DialFunc, cfg.MaxAllowedPacket = d.DialContext, dockerReadMost
	if err := cfg.Apply(mysql.Charset("utf8mb4", "")); err != nil {
		return nil, nil, err
	}
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, nil, err
	}
	// MariaDB and MySQL each know only one of the time limits. In ANSI mode
	// quotes would mean something else than wire.CheckRead takes them for.
	sqlMode := "SET SESSION sql_mode=''"
	if write { // values that don't fit are refused and not cut
		sqlMode = "SET SESSION sql_mode='STRICT_TRANS_TABLES'"
	}
	return open(sql.OpenDB(conn), append(only, sqlMode), []string{
		fmt.Sprintf("SET SESSION max_statement_time=%d", ms/1000), fmt.Sprintf("SET SESSION max_execution_time=%d", ms),
		"SET SESSION lock_wait_timeout=2", "SET SESSION innodb_lock_wait_timeout=2",
	})
}

func browseEngine(c container) string {
	if e := dbEngine(c); e != "" {
		return e
	}
	for _, m := range c.Mounts {
		if m.Destination == "/data/db" || m.Destination == "/bitnami/mongodb" {
			return "mongo"
		}
	}
	return ""
}

func dbContainers(ctx context.Context, project string) ([]*dbPlace, error) {
	l, err := containers(ctx, project)
	out := []*dbPlace{}
	for _, c := range l {
		if e := browseEngine(c); e != "" && c.Labels[projectKey] == project {
			out = append(out, &dbPlace{name: c.name(), service: c.service(), engine: e, c: c})
		}
	}
	return out, err
}

// looking is what to do in a database: one way for SQL, one for MongoDB.
type looking[T any] struct {
	sql   func(ctx context.Context, c *sql.Conn, engine string) (T, error)
	mongo func(ctx context.Context, c *mongoConn) (T, error)
}

// inDB does it with a read-only session, when it's its turn.
func inDB[T any](ctx context.Context, r wire.DockerDBRef, do looking[T]) (out T, err error) {
	p, err := findPlace(ctx, r)
	if err != nil {
		return out, err
	}
	return look(ctx, p, r.Name, r.Login, do)
}

func findPlace(ctx context.Context, r wire.DockerDBRef) (*dbPlace, error) {
	err := r.Validate()
	if err != nil {
		return nil, err
	}
	var l []*dbPlace
	if r.Host {
		l = hostPlaces(ctx)
	} else if l, err = dbContainers(ctx, r.Project); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(l, func(p *dbPlace) bool { return p.name == r.Container })
	if i < 0 {
		return nil, errors.New("that database isn't there any more")
	}
	return l[i], nil
}

// dbSession is a login that worked, for SQL or for MongoDB.
type dbSession struct {
	way   dbWay
	sql   *sql.Conn
	mongo *mongoConn
	done  func()
}

// open logs in with the first way that works. It gives up reading after most
// bytes.
func (p *dbPlace) open(ctx context.Context, name string, own *wire.DBLogin, write bool, most int64) (*dbSession, error) {
	if own != nil {
		if err := own.Validate(); err != nil {
			return nil, err
		}
	}
	p.ways = p.ways[:min(len(p.ways), 1)]
	if p.c.ID == "" {
		p.outside(own)
	} else if err := p.inside(ctx, own); err != nil {
		return nil, err
	}
	var refused error // the first refusal says the most
	for _, w := range p.ways {
		s, err := &dbSession{way: w}, error(nil)
		if w.d.most = most; p.engine == "mongo" {
			s.mongo, s.done, err = openMongo(ctx, w)
		} else {
			s.sql, s.done, err = openSQL(ctx, p.engine, name, w, write)
		}
		if err == nil {
			return s, nil
		}
		if refused == nil && !errors.Is(err, errNoSocket) {
			refused = err
		}
	}
	switch {
	case refused == nil:
		return nil, errNoSocket
	case wantsLogin(refused):
		return nil, errLocked{fmt.Errorf("it doesn't take the login: %w", refused)}
	}
	return nil, fmt.Errorf("can't log in to the database: %w", refused)
}

// errLocked wraps what a database says to a login it doesn't take.
type errLocked struct{ error }

func (e errLocked) Unwrap() error { return e.error }

func look[T any](ctx context.Context, p *dbPlace, name string, own *wire.DBLogin, do looking[T]) (out T, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*dockerReadTime)
	defer cancel()
	select {
	case dockerReading <- struct{}{}:
		defer func() { <-dockerReading }()
	case <-ctx.Done():
		return out, errors.New("somebody else's query is still running; try again in a moment")
	}
	most := int64(dockerReadMost)
	if p.engine == "mongo" {
		most = mongoReadMost
	}
	in, err := p.open(ctx, name, own, false, most)
	if err != nil {
		return out, err
	}
	defer in.done()
	limit, stop := context.WithTimeout(ctx, dockerReadTime+2*time.Second) // MySQL's own limit doesn't cover every statement
	defer stop()
	switch {
	case in.mongo == nil:
		out, err = do.sql(limit, in.sql, p.engine)
	case do.mongo == nil:
		err = errors.New("MongoDB doesn't speak SQL; use the filter of a collection")
	default:
		out, err = do.mongo(limit, in.mongo)
	}
	switch {
	case err == nil:
	case in.way.d.read.Load() > most:
		err = errors.New("the result is too big to show; pick fewer columns or rows")
	case limit.Err() != nil || tookTooLong(err):
		err = fmt.Errorf("it took longer than %d seconds, so it was stopped to spare the server", int(dockerReadTime.Seconds()))
	case wantsLogin(err):
		err = errLocked{err}
	}
	return out, err
}

func tookTooLong(err error) bool {
	var p *pq.Error
	var m *mysql.MySQLError
	var o *mongoError
	return errors.As(err, &p) && p.Code == "57014" || errors.As(err, &m) && (m.Number == 1969 || m.Number == 3024) || errors.As(err, &o) && o.code == 50
}

func wantsLogin(err error) bool {
	var p *pq.Error
	var m *mysql.MySQLError
	var o *mongoError
	return errors.As(err, &p) && (p.Code == "28P01" || p.Code == "28000") || errors.As(err, &m) && (m.Number == 1045 || m.Number == 1698) || errors.As(err, &o) && (o.code == 13 || o.code == 18)
}

func dockerDBs(ctx context.Context, r wire.DockerDBList) ([]wire.DockerDBServer, error) {
	if r.Project != "" && !wire.ValidProject(r.Project) {
		return nil, errors.New("that isn't the name of a Docker app")
	}
	l, err := dbContainers(ctx, r.Project)
	if err != nil {
		return nil, err
	}
	return listDBs(ctx, l, r.Logins), nil
}

func listDBs(ctx context.Context, l []*dbPlace, logins map[string]*wire.DBLogin) []wire.DockerDBServer {
	out := []wire.DockerDBServer{}
	for _, p := range l {
		s := wire.DockerDBServer{Container: p.name, Service: p.service, Engine: p.engine, Databases: []wire.DockerDBName{}}
		own, start := logins[p.name], "postgres" // there in every PostgreSQL, whatever else is
		if p.engine != "pg" {
			start = "information_schema"
		} else if own != nil && own.Source != "" {
			start = own.Source
		}
		_, err := look(ctx, p, start, own, looking[any]{
			sql:   func(ctx context.Context, x *sql.Conn, engine string) (any, error) { return nil, sqlNames(ctx, x, &s) },
			mongo: func(ctx context.Context, x *mongoConn) (any, error) { return nil, x.names(ctx, own, &s) },
		})
		if err != nil {
			s.Problem = err.Error()
			s.Locked = errors.As(err, &errLocked{})
		}
		out = append(out, s)
	}
	return out
}

func sqlNames(ctx context.Context, x *sql.Conn, s *wire.DockerDBServer) error {
	version, names := "SELECT version()", `SELECT s.schema_name, coalesce((SELECT sum(t.data_length+t.index_length) FROM information_schema.tables t WHERE t.table_schema=s.schema_name),0)
		FROM information_schema.schemata s WHERE s.schema_name NOT IN ('mysql','sys','performance_schema','information_schema') ORDER BY 1 LIMIT 1000`
	if s.Engine == "pg" {
		version, names = "SHOW server_version", `SELECT datname, CASE WHEN has_database_privilege(datname,'CONNECT') THEN pg_database_size(datname) ELSE 0 END
			FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname='postgres', 1 LIMIT 1000`
	}
	if err := x.QueryRowContext(ctx, version).Scan(&s.Version); err != nil {
		return err
	}
	rows, err := x.QueryContext(ctx, names)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n wire.DockerDBName
		if err := rows.Scan(&n.Name, &n.Bytes); err != nil {
			return err
		}
		s.Databases = append(s.Databases, n)
	}
	return rows.Err()
}

func dockerDBTables(ctx context.Context, r wire.DockerDBRef) ([]wire.DBTable, error) {
	return inDB(ctx, r, looking[[]wire.DBTable]{sql: dbTables, mongo: func(ctx context.Context, c *mongoConn) ([]wire.DBTable, error) { return c.collections(ctx, r.Name) }})
}

func dockerDBRows(ctx context.Context, r wire.DockerDBRows) (*wire.DBResult, error) {
	return inDB(ctx, r.On, looking[*wire.DBResult]{sql: func(ctx context.Context, c *sql.Conn, engine string) (*wire.DBResult, error) {
		r.Rows.Engine = engine
		return dbPage(ctx, c, r.Rows)
	}, mongo: func(ctx context.Context, c *mongoConn) (*wire.DBResult, error) { return c.page(ctx, r.On.Name, r.Rows) }})
}

// sideEffects finds functions that PostgreSQL itself marks as doing more than
// reading: ones that change settings, end connections or touch files are
// allowed in a read-only session. The second list runs SQL from text, which
// nobody has looked at.
const sideEffects = `SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE p.proname = ANY($1) AND (
	p.provolatile='v' AND NOT (n.nspname='pg_catalog' AND p.proname IN ('random','clock_timestamp','timeofday','gen_random_uuid','pg_database_size','pg_relation_size','pg_table_size','pg_indexes_size','pg_total_relation_size'))
	OR p.proname ~ '^(query|cursor|table|schema|database)_to_xml|^crosstab|^connectby|^dblink|^ts_stat$|^ts_rewrite$') LIMIT 1`

func dockerDBQuery(ctx context.Context, r wire.DockerDBSQL) (*wire.DBResult, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return inDB(ctx, r.On, looking[*wire.DBResult]{sql: func(ctx context.Context, c *sql.Conn, engine string) (*wire.DBResult, error) {
		calls, err := wire.CheckRead(engine, r.SQL)
		if err != nil {
			return nil, err
		}
		if !readStart.MatchString(r.SQL) {
			return nil, errors.New("this can only read, so start with SELECT, WITH, SHOW or EXPLAIN")
		}
		if engine == "pg" && len(calls) > 0 {
			var f string
			if err := c.QueryRowContext(ctx, sideEffects, pq.Array(calls)).Scan(&f); err == nil {
				return nil, fmt.Errorf("%s() can do more than read, so it isn't run here", f)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		return collect(ctx, c, r.SQL, wire.MaxRows)
	}})
}
