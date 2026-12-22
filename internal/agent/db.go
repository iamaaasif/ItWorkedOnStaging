package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var dbName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// pipe runs a program with its input and output connected, and returns the end
// of what it said if it fails.
func pipe(ctx context.Context, in io.Reader, out io.Writer, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(append(os.Environ(), "LC_ALL=C"), env...)
	var errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%s: %s", filepath.Base(name), msg[max(0, len(msg)-1000):])
	}
	return nil
}

func localSQL(ctx context.Context, sql string) error {
	return pipe(ctx, strings.NewReader(sql), io.Discard, nil, "mariadb", "--batch", "--protocol=socket", "-uroot")
}

// createDB makes a database on this server's MariaDB, with one user that can
// reach only it, and ties it to an app.
func (a *Agent) createDB(ctx context.Context, app string, d wire.Database) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if !d.Local() {
		return errors.New("this creates databases on the server only")
	}
	if !exists("/usr/sbin/mariadbd") {
		return errors.New("MariaDB isn't installed here yet; add it on the server's page")
	}
	unlock, err := a.lock(app)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := a.loadState(app)
	if err != nil {
		return err
	}
	var sql strings.Builder
	if !slices.Contains(st.DBs, d.Name) { // fails when something else already uses the name
		fmt.Fprintf(&sql, "CREATE DATABASE `%s` CHARACTER SET utf8mb4;\n", d.Name)
	}
	grant := strings.ReplaceAll(d.Name, "_", `\_`) // an underscore is a wildcard here
	for _, h := range []string{"localhost", "127.0.0.1"} {
		fmt.Fprintf(&sql, "CREATE USER IF NOT EXISTS '%[1]s'@'%[2]s';\nALTER USER '%[1]s'@'%[2]s' IDENTIFIED BY '%[3]s';\nGRANT ALL PRIVILEGES ON `%[4]s`.* TO '%[1]s'@'%[2]s';\n", d.User, h, d.Password, grant)
	}
	if err := localSQL(ctx, sql.String()); err != nil {
		return err
	}
	if !slices.Contains(st.DBs, d.Name) {
		st.DBs = append(st.DBs, d.Name)
	}
	return a.saveState(app, st)
}

func dropLocalDB(ctx context.Context, name string) error {
	if !dbName.MatchString(name) {
		return errors.New("bad database name")
	}
	return localSQL(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%[1]s`;\nDROP USER IF EXISTS '%[1]s'@'localhost', '%[1]s'@'127.0.0.1';\n", name))
}

func (a *Agent) dropDB(ctx context.Context, app, name string) error {
	unlock, err := a.lock(app)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := a.loadState(app)
	if err != nil {
		return err
	}
	if !slices.Contains(st.DBs, name) {
		return errors.New("that database doesn't belong to this app")
	}
	if err := dropLocalDB(ctx, name); err != nil {
		return err
	}
	st.DBs = slices.DeleteFunc(st.DBs, func(s string) bool { return s == name })
	return a.saveState(app, st)
}

// dbClient prepares the login for a database's command line tools. The files
// it writes hold the password, so cleanup must run.
func (a *Agent) dbClient(d wire.Database) (args, env []string, cleanup func(), err error) {
	if d.Local() {
		return []string{"--protocol=socket", "-uroot"}, nil, func() {}, nil
	}
	dir, err := os.MkdirTemp(a.StateDir, ".db-*")
	if err != nil {
		return nil, nil, nil, err
	}
	cleanup = func() { os.RemoveAll(dir) }
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, []byte(d.CA), 0o600); err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	if d.Engine == "pg" {
		env = []string{"PGHOST=" + d.Host, fmt.Sprintf("PGPORT=%d", d.Port), "PGUSER=" + d.User, "PGPASSWORD=" + d.Password, "PGSSLMODE=require", "PGCONNECT_TIMEOUT=20"}
		if d.CA != "" {
			env = append(env, "PGSSLMODE=verify-full", "PGSSLROOTCERT="+ca)
		}
		return nil, env, cleanup, nil
	}
	cnf := filepath.Join(dir, "client.cnf")
	text := fmt.Sprintf("[client]\nhost=%s\nport=%d\nuser=%s\npassword=\"%s\"\nssl\n", d.Host, d.Port, d.User, d.Password)
	if d.CA != "" {
		text += "ssl-ca=" + ca + "\nssl-verify-server-cert\n"
	}
	text += "[mysql]\nconnect_timeout=20\n" // the dump program doesn't know this one
	if err := os.WriteFile(cnf, []byte(text), 0o600); err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	return []string{"--defaults-extra-file=" + cnf}, nil, cleanup, nil
}

// ensureClient installs the tools that talk to a managed database.
func (a *Agent) ensureClient(ctx context.Context, d wire.Database, line func(string)) error {
	if d.Engine == "mysql" {
		if exists("/usr/bin/mariadb-dump") {
			return nil
		}
		if err := apt(ctx, line, "update"); err != nil {
			return err
		}
		return aptInstall(ctx, line, "mariadb-client")
	}
	if !exists("/usr/bin/psql") {
		if err := apt(ctx, line, "update"); err != nil {
			return err
		}
		if err := aptInstall(ctx, line, "postgresql-client", "postgresql-common"); err != nil {
			return err
		}
	}
	return nil
}

// grantDB lets a managed PostgreSQL user create tables in its own database.
// DigitalOcean creates both, but the admin owns the database.
func (a *Agent) grantDB(ctx context.Context, g wire.DBGrant, line func(string)) error {
	if err := g.Database.Validate(); err != nil {
		return err
	}
	if g.Local() {
		return errors.New("this is for managed databases")
	}
	if err := a.ensureClient(ctx, g.Database, line); err != nil {
		return err
	}
	if g.Engine == "pg" {
		admin := g.Database
		admin.User, admin.Password = g.AdminUser, g.AdminPassword
		_, env, done, err := a.dbClient(admin)
		if err != nil {
			return err
		}
		defer done()
		sql := fmt.Sprintf("GRANT ALL ON DATABASE \"%[1]s\" TO \"%[2]s\"; GRANT ALL ON SCHEMA public TO \"%[2]s\";", g.Name, g.User)
		if err := pipe(ctx, strings.NewReader(sql), io.Discard, env, "psql", "-qX", "-v", "ON_ERROR_STOP=1", "-d", g.Name); err != nil {
			return err
		}
	}
	return a.testDB(ctx, g.Database)
}

// testDB logs in the way the app will.
func (a *Agent) testDB(ctx context.Context, d wire.Database) error {
	args, env, done, err := a.dbClient(d)
	if err != nil {
		return err
	}
	defer done()
	if d.Engine == "pg" {
		return pipe(ctx, strings.NewReader("SELECT 1;"), io.Discard, env, "psql", "-qX", "-v", "ON_ERROR_STOP=1", "-d", d.Name)
	}
	return pipe(ctx, strings.NewReader("SELECT 1;"), io.Discard, env, "mariadb", append(args, "--batch", d.Name)...)
}

// dumpDB writes a consistent copy of a database without locking it.
func (a *Agent) dumpDB(ctx context.Context, d wire.Database, file string, line func(string)) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if err := a.ensureClient(ctx, d, line); err != nil {
		return err
	}
	args, env, done, err := a.dbClient(d)
	if err != nil {
		return err
	}
	defer done()
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if d.Engine == "pg" {
		dump := []string{"--no-owner", "--no-privileges", "--clean", "--if-exists", "-d", d.Name}
		err = pipe(ctx, nil, f, env, "pg_dump", dump...)
		if m := pgVersion.FindStringSubmatch(errText(err)); m != nil { // the cluster is newer than Ubuntu's tools
			line("Installing the PostgreSQL " + m[1] + " tools")
			if err := installPG(ctx, m[1], line); err != nil {
				return err
			}
			if err := errors.Join(f.Truncate(0), seekStart(f)); err != nil {
				return err
			}
			err = pipe(ctx, nil, f, env, "/usr/lib/postgresql/"+m[1]+"/bin/pg_dump", dump...)
		}
	} else {
		err = pipe(ctx, nil, f, env, "mariadb-dump", append(args, "--single-transaction", "--quick", "--routines", "--triggers", "--no-tablespaces", "--default-character-set=utf8mb4", d.Name)...)
	}
	return errors.Join(err, f.Close())
}

func seekStart(f *os.File) error { _, err := f.Seek(0, io.SeekStart); return err }
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var pgVersion = regexp.MustCompile(`server version: ([0-9]{2})[.0-9]*.*pg_dump version`)

func installPG(ctx context.Context, v string, line func(string)) error {
	if err := aptInstall(ctx, line, "postgresql-common"); err != nil {
		return err
	}
	if err := stream(ctx, line, "/usr/share/postgresql-common/pgdg/apt.postgresql.org.sh", "-y"); err != nil {
		return err
	}
	return aptInstall(ctx, line, "postgresql-client-"+v)
}

// loadDB replaces a database's contents with a dump.
func (a *Agent) loadDB(ctx context.Context, d wire.Database, file string, line func(string)) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if err := a.ensureClient(ctx, d, line); err != nil {
		return err
	}
	args, env, done, err := a.dbClient(d)
	if err != nil {
		return err
	}
	defer done()
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	if d.Engine == "pg" {
		return pipe(ctx, f, io.Discard, env, "psql", "-qX", "-v", "ON_ERROR_STOP=1", "--single-transaction", "-d", d.Name)
	}
	if d.Local() { // start empty, so tables made since the backup go too
		if err := localSQL(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%[1]s`;\nCREATE DATABASE `%[1]s` CHARACTER SET utf8mb4;\n", d.Name)); err != nil {
			return err
		}
	}
	return pipe(ctx, f, io.Discard, env, "mariadb", append(args, "--batch", d.Name)...)
}
