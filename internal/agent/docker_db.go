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
// watch-only server.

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

// insideDialer connects to a socket file in a container, and stops reading
// after dockerReadMost bytes.
type insideDialer struct {
	pid   int
	paths []string
	read  atomic.Int64
}

var errNoSocket = errors.New("the database doesn't answer inside its container")

func (d *insideDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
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
	if c.d.read.Load() > dockerReadMost {
		return 0, errors.New("too much data")
	}
	n, err := c.Conn.Read(b)
	c.d.read.Add(int64(n))
	return n, err
}

// openContainerDB logs in for one request. The session is read-only, and the
// limits in it hold even if the agent dies in the middle.
func openContainerDB(ctx context.Context, c inspected, engine, name string) (*sql.Conn, *insideDialer, func(), error) {
	d := &insideDialer{pid: c.State.Pid}
	ms := dockerReadTime.Milliseconds()
	var last error
	try := func(db *sql.DB, must, may []string) *sql.Conn {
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
			last = err
			return nil
		}
		for _, s := range may {
			_, _ = conn.ExecContext(ctx, s)
		}
		return conn
	}
	if engine == "pg" {
		port := first(c.env("PGPORT"), "5432")
		d.paths = []string{"/var/run/postgresql/.s.PGSQL." + port, "/tmp/.s.PGSQL." + port}
		dsn := ""
		for _, kv := range [][2]string{{"host", "localhost"}, {"user", first(c.secret("POSTGRES_USER"), "postgres")}, {"password", c.secret("POSTGRES_PASSWORD")}, {"dbname", name}, {"sslmode", "disable"}, {"application_name", "iwos (read only)"}} {
			dsn += kv[0] + "='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(kv[1]) + "' "
		}
		conn, err := pq.NewConnector(dsn)
		if err != nil {
			return nil, d, nil, err
		}
		conn.Dialer(d)
		db := sql.OpenDB(conn)
		if x := try(db, []string{
			"SET default_transaction_read_only=on",
			fmt.Sprintf("SET statement_timeout=%d", ms),
			"SET lock_timeout=2000",
			"SET standard_conforming_strings=on", // as wire.CheckRead reads them
		}, []string{"SET max_parallel_workers_per_gather=0", "SET temp_file_limit='256MB'"}); x != nil {
			return x, d, func() { x.Close(); db.Close() }, nil
		}
		return nil, d, nil, last
	}
	d.paths = []string{"/run/mysqld/mysqld.sock", "/var/run/mysqld/mysqld.sock", "/var/lib/mysql/mysql.sock", "/tmp/mysql.sock"}
	logins := [][2]string{{"root", c.secret("MARIADB_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD")}}
	if u := c.secret("MARIADB_USER", "MYSQL_USER"); u != "" { // root's password can be random, or changed since
		logins = append(logins, [2]string{u, c.secret("MARIADB_PASSWORD", "MYSQL_PASSWORD")})
	}
	for _, l := range logins {
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = l[0], l[1], "unix", "container", name
		cfg.DialFunc, cfg.MaxAllowedPacket = d.DialContext, dockerReadMost
		if err := cfg.Apply(mysql.Charset("utf8mb4", "")); err != nil {
			return nil, d, nil, err
		}
		conn, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, d, nil, err
		}
		db := sql.OpenDB(conn)
		// MariaDB and MySQL each know only one of the time limits. In ANSI mode
		// quotes would mean something else than wire.CheckRead takes them for.
		if x := try(db, []string{"SET SESSION TRANSACTION READ ONLY", "SET SESSION sql_mode=''"}, []string{
			fmt.Sprintf("SET SESSION max_statement_time=%d", ms/1000), fmt.Sprintf("SET SESSION max_execution_time=%d", ms),
			"SET SESSION lock_wait_timeout=2", "SET SESSION innodb_lock_wait_timeout=2",
		}); x != nil {
			return x, d, func() { x.Close(); db.Close() }, nil
		}
	}
	return nil, d, nil, last
}

func dbContainers(ctx context.Context, project string) ([]container, error) {
	l, err := containers(ctx, project)
	return slices.DeleteFunc(l, func(c container) bool {
		return dbEngine(c) == "" || c.Labels[projectKey] != project
	}), err
}

// inContainerDB runs fn with a read-only session, when it's its turn.
func inContainerDB[T any](ctx context.Context, r wire.DockerDBRef, fn func(ctx context.Context, c *sql.Conn, engine string) (T, error)) (out T, err error) {
	if err := r.Validate(); err != nil {
		return out, err
	}
	l, err := dbContainers(ctx, r.Project)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(l, func(c container) bool { return c.name() == r.Container })
	if i < 0 {
		return out, errors.New("that database container isn't there any more")
	}
	return readContainer(ctx, l[i], r.Name, fn)
}

func readContainer[T any](ctx context.Context, c container, name string, fn func(ctx context.Context, c *sql.Conn, engine string) (T, error)) (out T, err error) {
	if c.State != "running" {
		return out, errors.New("the container doesn't run")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*dockerReadTime)
	defer cancel()
	select {
	case dockerReading <- struct{}{}:
		defer func() { <-dockerReading }()
	case <-ctx.Done():
		return out, errors.New("somebody else's query is still running; try again in a moment")
	}
	in, err := inspect(ctx, []container{c})
	if err != nil {
		return out, err
	}
	engine := dbEngine(c)
	conn, d, done, err := openContainerDB(ctx, in[0], engine, name)
	if err != nil {
		if errors.Is(err, errNoSocket) {
			return out, errNoSocket
		}
		return out, fmt.Errorf("can't log in to the database: %w", err)
	}
	defer done()
	limit, stop := context.WithTimeout(ctx, dockerReadTime+2*time.Second) // MySQL's own limit doesn't cover every statement
	defer stop()
	out, err = fn(limit, conn, engine)
	switch {
	case err == nil:
	case d.read.Load() > dockerReadMost:
		err = errors.New("the result is too big to show; pick fewer columns or rows")
	case limit.Err() != nil || tookTooLong(err):
		err = fmt.Errorf("it took longer than %d seconds, so it was stopped to spare the server", int(dockerReadTime.Seconds()))
	}
	return out, err
}

func tookTooLong(err error) bool {
	var p *pq.Error
	var m *mysql.MySQLError
	return errors.As(err, &p) && p.Code == "57014" || errors.As(err, &m) && (m.Number == 1969 || m.Number == 3024)
}

func dockerDBs(ctx context.Context, project string) ([]wire.DockerDBServer, error) {
	if project != "" && !wire.ValidProject(project) {
		return nil, errors.New("that isn't the name of a Docker app")
	}
	l, err := dbContainers(ctx, project)
	if err != nil {
		return nil, err
	}
	out := []wire.DockerDBServer{}
	for _, c := range l {
		s := wire.DockerDBServer{Container: c.name(), Service: c.service(), Engine: dbEngine(c), Databases: []wire.DockerDBName{}}
		start := "postgres" // there in every PostgreSQL, whatever else is
		if s.Engine != "pg" {
			start = "information_schema"
		}
		_, err := readContainer(ctx, c, start, func(ctx context.Context, x *sql.Conn, engine string) (any, error) {
			version, names := "SELECT version()", `SELECT s.schema_name, coalesce((SELECT sum(t.data_length+t.index_length) FROM information_schema.tables t WHERE t.table_schema=s.schema_name),0)
				FROM information_schema.schemata s WHERE s.schema_name NOT IN ('mysql','sys','performance_schema','information_schema') ORDER BY 1 LIMIT 1000`
			if engine == "pg" {
				version, names = "SHOW server_version", `SELECT datname, CASE WHEN has_database_privilege(datname,'CONNECT') THEN pg_database_size(datname) ELSE 0 END
					FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname='postgres', 1 LIMIT 1000`
			}
			if err := x.QueryRowContext(ctx, version).Scan(&s.Version); err != nil {
				return nil, err
			}
			rows, err := x.QueryContext(ctx, names)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			for rows.Next() {
				var n wire.DockerDBName
				if err := rows.Scan(&n.Name, &n.Bytes); err != nil {
					return nil, err
				}
				s.Databases = append(s.Databases, n)
			}
			return nil, rows.Err()
		})
		if err != nil {
			s.Problem = err.Error()
		}
		out = append(out, s)
	}
	return out, nil
}

func dockerDBTables(ctx context.Context, r wire.DockerDBRef) ([]wire.DBTable, error) {
	return inContainerDB(ctx, r, dbTables)
}

func dockerDBRows(ctx context.Context, r wire.DockerDBRows) (*wire.DBResult, error) {
	return inContainerDB(ctx, r.On, func(ctx context.Context, c *sql.Conn, engine string) (*wire.DBResult, error) {
		r.Rows.Engine = engine
		return dbPage(ctx, c, r.Rows)
	})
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
	return inContainerDB(ctx, r.On, func(ctx context.Context, c *sql.Conn, engine string) (*wire.DBResult, error) {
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
	})
}
