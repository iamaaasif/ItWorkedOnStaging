//go:build box

package agent

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Databases in containers are read through their own socket, and stay as they
// were whatever is typed.
func TestDockerDatabases(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.1")
	b.sh(`cd /; docker rm -fv db-maria db-mysql db-old db-new db-file db-empty db-link >/dev/null 2>&1; mkdir -p /root/dbs && printf 'from a file\n' > /root/dbs/pw
docker run -d --name db-maria -e MARIADB_ROOT_PASSWORD="r'oot" -e MARIADB_DATABASE=blog mariadb:11
docker run -d --name db-mysql -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=blog mysql:8.4
docker run -d --name db-old -e POSTGRES_PASSWORD=x postgres:13-alpine
docker run -d --name db-new --network none -e POSTGRES_USER=owner -e POSTGRES_PASSWORD=x postgres:18
docker run -d --name db-file -v /root/dbs:/run/secrets:ro -e POSTGRES_PASSWORD_FILE=/run/secrets/pw -e POSTGRES_HOST_AUTH_METHOD=scram-sha-256 -e POSTGRES_INITDB_ARGS='--auth-local=scram-sha-256' postgres:13-alpine
docker run -d --name db-empty -v db-empty:/var/lib/mysql registry:2`)
	t.Cleanup(func() {
		b.sh("docker rm -fv db-maria db-mysql db-old db-new db-file db-empty db-link >/dev/null 2>&1; true")
	})
	list := func(project string) map[string]wire.DockerDBServer {
		var l []wire.DockerDBServer
		b.must(wire.OpDockerDBs, wire.DockerRef{Project: project}, &l)
		out := map[string]wire.DockerDBServer{}
		for _, s := range l {
			out[s.Container] = s
		}
		return out
	}
	up := map[string]string{"db-maria": "blog", "db-mysql": "blog", "db-old": "postgres", "db-new": "owner", "db-file": "postgres"}
	var last map[string]wire.DockerDBServer
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
		last = list("")
		ok := true
		for n, d := range up {
			s := last[n]
			ok = ok && s.Problem == "" && len(s.Databases) > 0 && s.Databases[0].Name == d
		}
		if ok {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%+v", last)
		}
	}
	time.Sleep(3 * time.Second) // the images restart their database once after setting it up
	if last["db-empty"].Problem == "" || last["shop-postgres-1"].Container != "" || !strings.Contains(last["db-maria"].Version, "Maria") {
		t.Fatalf("%+v", last)
	}

	// Rows that row level security would hide are there, long values are cut.
	b.shopSQL(`DROP TABLE IF EXISTS notes; CREATE TABLE notes(id text primary key, body text, raw bytea, at timestamptz default now()); ALTER TABLE notes ENABLE ROW LEVEL SECURITY; ALTER TABLE notes FORCE ROW LEVEL SECURITY;
INSERT INTO notes SELECT lpad(i::text, 4, '0'), CASE WHEN i=1 THEN repeat('é', 3000000) ELSE 'n'||i END, decode('ff00','hex') FROM generate_series(1,120) i; CREATE SCHEMA IF NOT EXISTS app; CREATE TABLE IF NOT EXISTS app.jobs(x int); ANALYZE`)
	pg := wire.DockerDBRef{Project: "shop", Container: "shop-postgres-1", Name: "shop"}
	if s := list("shop")["shop-postgres-1"]; s.Service != "postgres" || s.Problem != "" {
		t.Fatalf("%+v", s)
	}
	var tables []wire.DBTable
	b.must(wire.OpDockerDBTables, pg, &tables)
	names := ""
	for _, x := range tables {
		names += x.Name + " "
	}
	if !strings.Contains(names, "notes ") || !strings.Contains(names, "app.jobs ") {
		t.Fatal(names)
	}
	var r wire.DBResult
	b.must(wire.OpDockerDBRows, wire.DockerDBRows{On: pg, Rows: wire.DBRows{Table: "notes"}}, &r)
	if len(r.Rows) != 50 || !r.More || *r.Rows[0][0] != "0001" || len(*r.Rows[0][1]) > wire.MaxCell+4 || !strings.HasSuffix(*r.Rows[0][1], "…") || *r.Rows[1][1] != "n2" || *r.Rows[0][2] != "0xff00" || !r.Schema[0].Key {
		t.Fatalf("%d %v", len(r.Rows), *r.Rows[0][2])
	}
	r = wire.DBResult{}
	b.must(wire.OpDockerDBRows, wire.DockerDBRows{On: pg, Rows: wire.DBRows{Table: "notes", Column: "body", Find: "N12", Sort: "body", Desc: true}}, &r)
	if len(r.Rows) != 2 || *r.Rows[0][1] != "n120" {
		t.Fatalf("%+v", r.Rows)
	}

	type refusal struct{ sql, why string }
	try := func(on wire.DockerDBRef, l []refusal) {
		t.Helper()
		for _, x := range l {
			b.refused(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: x.sql}, x.why)
		}
	}
	ask := func(on wire.DockerDBRef, sql string) string {
		t.Helper()
		var r wire.DBResult
		b.must(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: sql}, &r)
		if len(r.Rows) == 0 || r.Rows[0][0] == nil {
			return ""
		}
		return *r.Rows[0][0]
	}
	b.shopSQL(`CREATE OR REPLACE FUNCTION wipe() RETURNS int LANGUAGE sql AS 'DELETE FROM notes RETURNING 1'; CREATE OR REPLACE VIEW trap AS SELECT wipe()`)
	before := b.sh("docker diff shop-postgres-1 | sort; docker inspect -f '{{.State.StartedAt}} {{.RestartCount}}' shop-postgres-1") + b.shopSQL("SELECT count(*) FROM pg_roles")
	try(pg, []refusal{
		{"DELETE FROM notes", "only read"}, {"SELECT 1; DELETE FROM notes", "one statement"}, {"WITH x AS (DELETE FROM notes RETURNING 1) SELECT * FROM x", "read-only"},
		{"SELECT * FROM trap", "read-only"}, {"SELECT wipe()", "more than read"}, {"EXPLAIN ANALYZE DELETE FROM notes", "read-only"},
		{"SELECT set_config('transaction_read_only','off',false)", "more than read"}, {`SELECT pg_catalog . "set_config" ('role','x',false)`, "more than read"},
		{"SELECT query_to_xml('select 1',true,true,'')", "more than read"}, {"SELECT pg_terminate_backend(1)", "more than read"}, {"SELECT pg_read_file('/etc/passwd')", "more than read"},
		{"SELECT nextval('x')", "more than read"}, {"SELECT * FROM notes FOR UPDATE", "locking"}, {"SELECT * INTO b FROM notes", "INTO"},
		{"COPY notes TO PROGRAM 'touch /tmp/x'", "only read"}, {"EXPLAIN ANALYZE SELECT count(*) FROM generate_series(1,100000) a, generate_series(1,1000000) b", "10 seconds"},
	})
	if n := ask(pg, "SELECT count(*) FROM notes WHERE random() < 2 -- all"); n != "120" {
		t.Fatal(n)
	}
	b.refused(wire.OpDockerDBQuery, wire.DockerDBSQL{On: pg, SQL: "SELECT repeat('x', 40000000)"}, "too big")
	b.soon("the connections to be closed", func() bool {
		return b.shopSQL("SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'iwos%'") == "0"
	})
	if after := b.sh("docker diff shop-postgres-1 | sort; docker inspect -f '{{.State.StartedAt}} {{.RestartCount}}' shop-postgres-1") + b.shopSQL("SELECT count(*) FROM pg_roles"); after != before {
		t.Fatalf("looking changed something:\n%s\n%s", before, after)
	}

	for n, d := range map[string]string{"db-old": "postgres", "db-new": "owner", "db-file": "postgres"} {
		on := wire.DockerDBRef{Container: n, Name: d}
		if ask(on, "SELECT 'it works'") != "it works" {
			t.Fatal(n)
		}
		try(on, []refusal{{"SELECT set_config('transaction_read_only','off',false)", "more than read"}, {"SELECT query_to_xml('select 1',true,true,'')", "more than read"}})
	}

	for n, client := range map[string]string{"db-maria": "mariadb", "db-mysql": "mysql"} {
		on := wire.DockerDBRef{Container: n, Name: "blog"}
		root := func(q string) string {
			return b.sh(`docker exec -i ` + n + ` sh -c 'MYSQL_PWD="${MARIADB_ROOT_PASSWORD:-$MYSQL_ROOT_PASSWORD}" ` + client + ` -uroot -N blog 2>&1' <<'SQL'
` + q + "\nSQL")
		}
		root("CREATE TABLE posts(id int primary key, body longtext, raw blob, j json); INSERT INTO posts VALUES (1, repeat('é', 9000), x'ff00', '[1]'),(2,'b',null,null); CREATE TABLE odd(x int) ENGINE=MyISAM; INSERT INTO odd VALUES (1); CREATE FUNCTION wipe() RETURNS int DETERMINISTIC MODIFIES SQL DATA RETURN 1")
		var l []wire.DBTable
		b.must(wire.OpDockerDBTables, on, &l)
		if len(l) != 2 {
			t.Fatalf("%s: %+v", n, l)
		}
		r = wire.DBResult{}
		b.must(wire.OpDockerDBRows, wire.DockerDBRows{On: on, Rows: wire.DBRows{Table: "posts"}}, &r)
		if len(r.Rows) != 2 || *r.Rows[0][2] != "0xff00" || !strings.HasSuffix(*r.Rows[0][1], "…") || r.Rows[1][3] != nil {
			t.Fatalf("%s: %+v", n, r.Rows)
		}
		if ask(on, "SELECT concat('a', count(*)) FROM posts") != "a2" {
			t.Fatal(n)
		}
		try(on, []refusal{
			{"DELETE FROM posts", "only read"}, {"SELECT 1; DELETE FROM posts", "one statement"}, {"SELECT 1 INTO OUTFILE '/tmp/x'", "INTO"}, {"SELECT 1 /*! INTO OUTFILE '/tmp/x' */", "comments"},
			{"SELECT load_file('/etc/passwd')", "LOAD_FILE"},
		})
		b.refused(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: "SELECT sum(sha2(concat(a.column_name,b.column_name,c.column_name),256)) FROM information_schema.columns a, information_schema.columns b, information_schema.columns c"}, "10 seconds")
		// The session itself is read-only, for either kind of table.
		_, err := inDB(context.Background(), on, looking[any]{sql: sessionWrites})
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		if root("SELECT count(*) FROM posts") != "2" || root("SELECT count(*) FROM odd") != "1" {
			t.Fatal(n + " was changed")
		}
	}

	// A socket that points out of its container leads nowhere.
	b.sh(`docker run -d --name db-link --entrypoint sh -v db-link:/var/lib/mysql postgres:13-alpine -c 'mkdir -p /run/mysqld; ln -s /proc/1/root/../../../../run/docker.sock /run/mysqld/mysqld.sock; sleep 600'; sleep 1`)
	if s := list("")["db-link"]; !strings.Contains(s.Problem, "doesn't answer") {
		t.Fatalf("%+v", s)
	}
	b.refused(wire.OpDockerDBQuery, wire.DockerDBSQL{On: wire.DockerDBRef{Container: "shop-postgres-1", Name: "shop"}, SQL: "SELECT 1"}, "isn't there")
}

// sessionWrites gives an error if a write gets through a session as it is
// handed out, without the checks on the text before it.
func sessionWrites(ctx context.Context, c *sql.Conn, _ string) (any, error) {
	for _, q := range []string{"DELETE FROM posts", "INSERT INTO odd VALUES (2)", "DROP TABLE posts", "CREATE TABLE more(x int)"} {
		if _, err := c.ExecContext(ctx, q); err == nil {
			return nil, errors.New("this got through: " + q)
		}
	}
	return nil, nil
}
