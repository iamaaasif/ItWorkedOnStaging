package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const (
	readTime  = 20 * time.Second
	writeTime = 10 * time.Minute
)

// openDB logs in as the app's own user, over one connection that is made for
// this request and closed after it.
func (a *Agent) openDB(ctx context.Context, d wire.Database, readOnly bool, limit time.Duration) (*sql.Conn, func(), error) {
	if err := d.Validate(); err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*sql.Conn, func(), error) { return nil, nil, err }
	host, port := d.Host, d.Port
	if d.Local() {
		host, port = "127.0.0.1", 3306
	}
	var db *sql.DB
	var setup []string
	clean := func() {}
	ms := limit.Milliseconds()
	if d.Engine == "pg" {
		mode := "require"
		dir, err := os.MkdirTemp(a.StateDir, ".db-*")
		if err != nil {
			return fail(err)
		}
		clean = func() { os.RemoveAll(dir) }
		dsn := ""
		for _, kv := range [][2]string{{"host", host}, {"port", strconv.Itoa(port)}, {"user", d.User}, {"password", d.Password}, {"dbname", d.Name}, {"connect_timeout", "15"}} {
			dsn += kv[0] + "='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(kv[1]) + "' "
		}
		if d.CA != "" {
			ca := filepath.Join(dir, "ca.pem")
			if err := os.WriteFile(ca, []byte(d.CA), 0o600); err != nil {
				clean()
				return fail(err)
			}
			mode = "verify-full"
			dsn += "sslrootcert='" + ca + "' "
		}
		c, err := pq.NewConnector(dsn + "sslmode=" + mode)
		if err != nil {
			clean()
			return fail(err)
		}
		db = sql.OpenDB(c)
		setup = []string{fmt.Sprintf("SET statement_timeout=%d", ms)}
		if readOnly {
			setup = append(setup, "SET default_transaction_read_only=on")
		}
	} else {
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = d.User, d.Password, "tcp", net.JoinHostPort(host, strconv.Itoa(port)), d.Name
		cfg.Timeout, cfg.MultiStatements = 15*time.Second, false
		if err := cfg.Apply(mysql.Charset("utf8mb4", "")); err != nil {
			return fail(err)
		}
		if !d.Local() {
			cfg.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
			if d.CA != "" {
				pool := x509.NewCertPool()
				if !pool.AppendCertsFromPEM([]byte(d.CA)) {
					return fail(errors.New("the cluster's certificate can't be read"))
				}
				cfg.TLS.RootCAs = pool
			}
		}
		c, err := mysql.NewConnector(cfg)
		if err != nil {
			return fail(err)
		}
		db = sql.OpenDB(c)
		if readOnly {
			setup = []string{"SET SESSION TRANSACTION READ ONLY"}
		}
	}
	done := func() { db.Close(); clean() }
	conn, err := db.Conn(ctx)
	if err != nil {
		done()
		return fail(err)
	}
	done = func() { conn.Close(); db.Close(); clean() } // the pool doesn't close one that is handed out
	for _, s := range setup {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			done()
			return fail(err)
		}
	}
	if d.Engine == "mysql" { // MariaDB and MySQL each know only one of these
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION max_statement_time=%d", ms/1000)); err != nil {
			_, _ = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION max_execution_time=%d", ms))
		}
	}
	return conn, done, nil
}

func quoteName(engine, n string) string {
	if engine == "pg" {
		return pq.QuoteIdentifier(n)
	}
	return "`" + strings.ReplaceAll(n, "`", "``") + "`"
}

func (a *Agent) dbTables(ctx context.Context, d wire.Database) ([]wire.DBTable, error) {
	ctx, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	c, done, err := a.openDB(ctx, d, true, readTime)
	if err != nil {
		return nil, err
	}
	defer done()
	return dbTables(ctx, c, d.Engine)
}

func dbTables(ctx context.Context, c *sql.Conn, engine string) ([]wire.DBTable, error) {
	q := "SELECT table_name, table_type='VIEW', coalesce(table_rows,0), coalesce(data_length+index_length,0) FROM information_schema.tables WHERE table_schema=database() ORDER BY table_name LIMIT 5000"
	if engine == "pg" {
		q = `SELECT CASE WHEN n.nspname='public' THEN c.relname ELSE n.nspname||'.'||c.relname END, c.relkind IN ('v','m'), greatest(c.reltuples,0)::bigint,
			CASE WHEN c.relkind='v' THEN 0 ELSE pg_total_relation_size(c.oid) END
			FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE c.relkind IN ('r','v','m','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%' ORDER BY 1 LIMIT 5000`
	}
	r, err := c.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := []wire.DBTable{}
	for r.Next() {
		var t wire.DBTable
		if err := r.Scan(&t.Name, &t.View, &t.Rows, &t.Bytes); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, r.Err()
}

// tableRef is a table's name the way SQL needs it. Tables of another schema
// are listed with that in front.
func tableRef(engine, name string) (schema, table, ref string) {
	schema, table = "public", name
	if engine == "pg" {
		if s, t, ok := strings.Cut(name, "."); ok {
			schema, table = s, t
		}
		return schema, table, quoteName(engine, schema) + "." + quoteName(engine, table)
	}
	return "", name, quoteName(engine, name)
}

func dbColumns(ctx context.Context, c *sql.Conn, engine, name string) ([]wire.DBColumn, error) {
	schema, table, _ := tableRef(engine, name)
	q, args := "SELECT column_name, column_type, is_nullable='YES', column_key='PRI', coalesce(column_default,'') FROM information_schema.columns WHERE table_schema=database() AND table_name=? ORDER BY ordinal_position", []any{table}
	if engine == "pg" {
		q, args = `SELECT a.attname, format_type(a.atttypid,a.atttypmod), NOT a.attnotnull,
			coalesce(a.attnum = ANY((SELECT i.indkey FROM pg_index i WHERE i.indrelid=a.attrelid AND i.indisprimary)::int2[]),false), coalesce(pg_get_expr(d.adbin,d.adrelid),'')
			FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
			WHERE n.nspname=$1 AND c.relname=$2 AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`, []any{schema, table}
	}
	r, err := c.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []wire.DBColumn
	for r.Next() {
		var x wire.DBColumn
		if err := r.Scan(&x.Name, &x.Type, &x.Null, &x.Key, &x.Default); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, r.Err()
}

var (
	pgLong    = regexp.MustCompile(`^(text|character varying|jsonb?|xml|tsvector)\b`)
	mysqlLong = regexp.MustCompile(`^(varchar|varbinary|json|(tiny|medium|long)?(text|blob))\b`)
)

func (a *Agent) dbRows(ctx context.Context, q wire.DBRows) (*wire.DBResult, error) {
	ctx, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	c, done, err := a.openDB(ctx, q.Database, true, readTime)
	if err != nil {
		return nil, err
	}
	defer done()
	return dbPage(ctx, c, q)
}

func dbPage(ctx context.Context, c *sql.Conn, q wire.DBRows) (*wire.DBResult, error) {
	cols, err := dbColumns(ctx, c, q.Engine, q.Table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, errors.New("that table isn't there any more")
	}
	has := func(n string) bool {
		return slices.ContainsFunc(cols, func(x wire.DBColumn) bool { return x.Name == n })
	}
	if q.Sort != "" && !has(q.Sort) || q.Column != "" && !has(q.Column) || q.Offset < 0 {
		return nil, errors.New("that column isn't there any more")
	}
	_, _, ref := tableRef(q.Engine, q.Table)
	// Long values are cut in the database already, so that a page of big ones
	// doesn't have to come over first.
	pick := make([]string, len(cols))
	for i, x := range cols {
		n := quoteName(q.Engine, x.Name)
		pick[i] = "t." + n
		if pgLong.MatchString(x.Type) && q.Engine == "pg" {
			pick[i] = fmt.Sprintf("left(t.%s::text, %d) AS %s", n, wire.MaxCell+1, n)
		} else if x.Type == "bytea" && q.Engine == "pg" {
			pick[i] = fmt.Sprintf("substring(t.%s from 1 for %d) AS %s", n, wire.MaxCell+1, n)
		} else if q.Engine != "pg" && mysqlLong.MatchString(x.Type) {
			pick[i] = fmt.Sprintf("LEFT(t.%s, %d) AS %s", n, wire.MaxCell+1, n)
		}
	}
	text, args := "SELECT "+strings.Join(pick, ", ")+" FROM "+ref+" AS t", []any{}
	if q.Column != "" && q.Find != "" {
		find := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q.Find) + "%"
		args = append(args, find)
		if q.Engine == "pg" {
			text += " WHERE t." + quoteName("pg", q.Column) + "::text ILIKE $1 ESCAPE '!'"
		} else {
			text += " WHERE CAST(t." + quoteName("mysql", q.Column) + " AS CHAR) LIKE ? ESCAPE '!'"
		}
	}
	var order []string
	dir := ""
	if q.Desc {
		dir = " DESC"
	}
	if q.Sort != "" {
		order = append(order, "t."+quoteName(q.Engine, q.Sort)+dir)
	}
	for _, x := range cols { // the key makes pages follow each other
		if x.Key && x.Name != q.Sort {
			order = append(order, "t."+quoteName(q.Engine, x.Name))
		}
	}
	if len(order) > 0 {
		text += " ORDER BY " + strings.Join(order, ", ")
	}
	text += fmt.Sprintf(" LIMIT %d OFFSET %d", wire.MaxRows/4+1, q.Offset)
	res, err := collect(ctx, c, text, wire.MaxRows/4, args...)
	if err != nil {
		return nil, err
	}
	res.Schema = cols
	return res, nil
}

// readStart is what a statement that only looks begins with. The session is
// read-only as well; this gives a clear answer before the database is asked.
var readStart = regexp.MustCompile(`(?is)^(?:\s+|--[^\n]*\n|#[^\n]*\n|/\*[^!].*?\*/|\()*(select|with|show|explain|describe|desc|table|values)\b`)

func (a *Agent) dbQuery(ctx context.Context, q wire.DBSQL) (*wire.DBResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if !readStart.MatchString(q.SQL) {
		return nil, errors.New("this can only read; use Run as a change for a statement that changes something")
	}
	ctx, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	c, done, err := a.openDB(ctx, q.Database, true, readTime)
	if err != nil {
		return nil, err
	}
	defer done()
	return collect(ctx, c, q.SQL, wire.MaxRows)
}

// dbChange runs one statement for real. The panel has asked twice by now; what
// is never allowed is refused here as well.
func (a *Agent) dbChange(ctx context.Context, q wire.DBSQL) (*wire.DBResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if _, err := wire.ReadStatement(q.Engine, q.SQL); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTime)
	defer cancel()
	c, done, err := a.openDB(ctx, q.Database, false, writeTime)
	if err != nil {
		return nil, err
	}
	defer done()
	start := time.Now()
	var r sql.Result
	if q.Engine == "pg" { // a prepared statement can't hold a second one
		st, err := c.PrepareContext(ctx, q.SQL)
		if err != nil {
			return nil, err
		}
		defer st.Close()
		r, err = st.ExecContext(ctx)
		if err != nil {
			return nil, err
		}
	} else if r, err = c.ExecContext(ctx, q.SQL); err != nil {
		return nil, err
	}
	out := &wire.DBResult{Ms: time.Since(start).Milliseconds()}
	out.Changed, _ = r.RowsAffected()
	return out, nil
}

// collect runs a query and keeps the first rows of what it gives.
func collect(ctx context.Context, c *sql.Conn, text string, most int, args ...any) (*wire.DBResult, error) {
	ctx, stop := context.WithCancel(ctx) // ends a query whose other rows nobody wants
	defer stop()
	start := time.Now()
	var r *sql.Rows
	var err error
	if _, isPG := driverOf(c); isPG {
		st, e := c.PrepareContext(ctx, text)
		if e != nil {
			return nil, e
		}
		defer st.Close()
		r, err = st.QueryContext(ctx, args...)
	} else {
		r, err = c.QueryContext(ctx, text, args...)
	}
	if err != nil {
		return nil, err
	}
	defer func() { stop(); r.Close() }()
	out := &wire.DBResult{Rows: [][]*string{}}
	if out.Columns, err = r.Columns(); err != nil {
		return nil, err
	}
	raw := make([]sql.RawBytes, len(out.Columns))
	into := make([]any, len(raw))
	for i := range raw {
		into[i] = &raw[i]
	}
	total := 0
	for r.Next() {
		if len(out.Rows) == most || total > 3<<20 {
			out.More = true
			out.Ms = time.Since(start).Milliseconds()
			return out, nil
		}
		if err := r.Scan(into...); err != nil {
			return nil, err
		}
		row := make([]*string, len(raw))
		for i, b := range raw {
			if b != nil {
				s := cell(b)
				total += len(s)
				row[i] = &s
			}
		}
		out.Rows = append(out.Rows, row)
	}
	out.Ms = time.Since(start).Milliseconds()
	return out, r.Err()
}

func driverOf(c *sql.Conn) (name string, pg bool) {
	_ = c.Raw(func(d any) error {
		name = fmt.Sprintf("%T", d)
		return nil
	})
	return name, strings.HasPrefix(name, "*pq.")
}

func cell(b []byte) string {
	cut := len(b) > wire.MaxCell
	if cut {
		b = b[:wire.MaxCell]
		for i := 0; i < 3 && !utf8.Valid(b); i++ { // not in the middle of a letter
			b = b[:len(b)-1]
		}
	}
	s := string(b)
	if !utf8.Valid(b) {
		s = "0x" + hex.EncodeToString(b[:min(len(b), 64)])
		cut = cut || len(b) > 64
	}
	if cut {
		s += "…"
	}
	return s
}
