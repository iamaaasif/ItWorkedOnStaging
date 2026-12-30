//go:build box

package agent

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const seedPG = `CREATE ROLE "shop app" LOGIN PASSWORD 'pw'; CREATE DATABASE "my shop" OWNER "shop app";
\connect "my shop"
SET ROLE "shop app"; CREATE TABLE items(id serial primary key, name text, raw bytea); INSERT INTO items(name,raw) SELECT 'n'||i||E'\n\\r', decode('00ff','hex') FROM generate_series(1,500) i;
CREATE VIEW cheap AS SELECT * FROM items WHERE id<10; CREATE FUNCTION twice(int) RETURNS int LANGUAGE sql AS 'SELECT $1*2'; RESET ROLE;
ALTER DATABASE "my shop" SET work_mem='5MB'; COMMENT ON DATABASE "my shop" IS 'x';`

const seedMy = "DROP DATABASE IF EXISTS `my shop`; CREATE DATABASE `my shop` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; USE `my shop`; " +
	"CREATE TABLE items(id int primary key auto_increment, name varchar(80), raw blob, KEY(name)); CREATE TABLE seen(x int);\n" +
	"INSERT INTO items(name,raw) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<500) SELECT concat('é😀 ',i), 0x00ff27 FROM n;\n" +
	"CREATE VIEW cheap AS SELECT * FROM items WHERE id<10; CREATE TRIGGER t AFTER DELETE ON items FOR EACH ROW INSERT INTO seen VALUES (OLD.id);\n" +
	"DELIMITER //\nCREATE PROCEDURE p() BEGIN SELECT 1; END//\nDELIMITER ;\n"

// ownWays goes through a backup, a change, going back, and a copy, for one
// database with 500 items in it.
func (b box) ownWays(on wire.DockerDBRef, engine string, seedTables int) {
	b.Helper()
	ask := func(on wire.DockerDBRef, sql string) string {
		b.Helper()
		var r wire.DBResult
		b.must(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: sql}, &r)
		if len(r.Rows) == 0 || r.Rows[0][0] == nil {
			return ""
		}
		return *r.Rows[0][0]
	}
	count := func(on wire.DockerDBRef) string { b.Helper(); return ask(on, "SELECT count(*) FROM items") }
	var s, last wire.DBSaved
	repo := boxRepo
	repo.URL += "-db"
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on, Keep: wire.Keep{Last: 9}}, &s)
	if s.Engine != engine || s.Version == "" || s.New.ID == "" || exists(b.a.ownDumps()) {
		b.Fatalf("%+v", s)
	}
	quick := ask(on, "SELECT name FROM items WHERE id=7")
	write := func(sql string, n int64) {
		b.Helper()
		var r wire.DBResult
		b.must(wire.OpDBWrite, wire.DockerDBSQL{On: on, SQL: sql}, &r)
		if n >= 0 && r.Changed != n {
			b.Fatalf("%s: %d", sql, r.Changed)
		}
	}
	write("DELETE FROM items WHERE id>100", 400)
	write("CREATE TABLE later(x int)", -1)
	for _, x := range [][2]string{{"DROP DATABASE x", "can't be run here"}, {"SELECT 1", "only INSERT"}, {"DELETE FROM items; DELETE FROM items", ""}, {"CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'", "only INSERT"},
		{"GRANT ALL ON items TO x", "can't be run here"}} {
		b.refused(wire.OpDBWrite, wire.DockerDBSQL{On: on, SQL: x[0]}, x[1])
	}
	bad := [][2]string{{"UPDATE items SET name=load_file('/etc/passwd')", "LOAD_FILE"}, {"DELETE FROM mysql.user", "reaches into mysql"}, {"CREATE TABLE y(x int) DATA DIRECTORY='/tmp'", "files"}}
	if engine == "pg" {
		bad = [][2]string{{"UPDATE items SET name=pg_read_file('/etc/passwd')", "can do more"}, {"COPY items FROM PROGRAM 'id'", "only INSERT"}, {"UPDATE pg_catalog.pg_authid SET rolsuper=true", "own tables"},
			{"DO $$ BEGIN END $$", "only INSERT"}, {"UPDATE pg_authid SET rolsuper=true", "own tables"}, {`INSERT INTO "pg_authid" DEFAULT VALUES`, "own tables"}}
		if o := ask(on, "SELECT relowner::regrole::text FROM pg_class WHERE relname='later'"); o != ask(on, "SELECT relowner::regrole::text FROM pg_class WHERE relname='items'") {
			b.Fatal("the new table belongs to " + o)
		}
	}
	for _, x := range bad {
		b.refused(wire.OpDBWrite, wire.DockerDBSQL{On: on, SQL: x[0]}, x[1])
	}
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on, Keep: wire.Keep{Last: 9}}, &last)
	if len(last.Left) < 2 {
		b.Fatalf("%+v", last)
	}

	// A copy, next to the live one.
	load := wire.DBLoad{Repo: repo, Snapshot: s.New.ID, Engine: engine, From: on.Name, On: on}
	b.refused(wire.OpDBLoad, load, "already a database named")
	load.On.Name = "copy of $1"
	b.refused(wire.OpDBLoad, load, "quotes, slashes or $")
	load.On.Name = "copy of it"
	b.must(wire.OpDBLoad, load, nil)
	if n, live := count(load.On), count(on); n != "500" || live != "100" || ask(load.On, "SELECT name FROM items WHERE id=7") != quick || ask(load.On, "SELECT count(*) FROM cheap") != "9" {
		b.Fatal(n, live)
	}
	load.Over = true
	load.Snapshot = last.New.ID // one with another number of rows
	b.must(wire.OpDBLoad, load, nil)
	if n := count(load.On); n != "100" {
		b.Fatal(n)
	}
	// Over the live one, whose connections are cut.
	load.On, load.Snapshot, load.Undo = on, s.New.ID, &wire.SnapshotRef{Repo: repo, Snapshot: last.New.ID}
	b.must(wire.OpDBLoad, load, nil)
	var l []wire.DBTable
	b.must(wire.OpDockerDBTables, on, &l)
	if n := count(on); n != "500" || len(l) != seedTables {
		b.Fatalf("%s %+v", n, l)
	}
	write("INSERT INTO items(name) VALUES ('works')", 1)
	// A dump that breaks off changes nothing.
	p, err := findPlace(context.Background(), on)
	if err != nil {
		b.Fatal(err)
	}
	ses, err := p.open(context.Background(), p.start(on.Name, on.Login), on.Login, true, math.MaxInt64)
	if err != nil {
		b.Fatal(err)
	}
	defer ses.done()
	broken := b.TempDir() + "/dump.sql"
	text := "\\connect x\nCREATE TABLE a(x int);\nNONSENSE;\n"
	meta := &dumped{Engine: engine, Name: on.Name, Charset: "utf8mb4", Collate: "utf8mb4_bin"}
	if engine == "pg" {
		text = "CREATE DATABASE " + pgQuote(on.Name) + ";\n" + text
	}
	_ = os.WriteFile(broken, []byte(strings.TrimPrefix(text, map[string]string{"mysql": "\\connect x\n"}[engine])), 0o600)
	if t := (dbTool{p, ses.way}); engine == "pg" {
		err = t.loadPG(context.Background(), ses.sql, load, meta, broken, func(string) {})
	} else {
		err = t.putMySQL(context.Background(), ses.sql, load, meta, broken, nil, func(string) {})
	}
	if err == nil || count(on) != "501" {
		b.Fatal(err)
	}
	var all []wire.DockerDBServer
	op := wire.OpDockerDBs
	if on.Host {
		op = wire.OpHostDBs
	}
	b.must(op, wire.DockerDBList{Logins: map[string]*wire.DBLogin{on.Container: on.Login}}, &all)
	for _, s := range all {
		for _, d := range s.Databases {
			if s.Container == on.Container && strings.HasPrefix(d.Name, "iwos_") {
				b.Fatal(d.Name + " was left behind")
			}
		}
	}
}

func (b box) mongoWays(on wire.DockerDBRef) {
	b.Helper()
	var s, last wire.DBSaved
	repo := boxRepo
	repo.URL += "-db"
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on, Keep: wire.Keep{Last: 9}}, &s)
	count := func(on wire.DockerDBRef, filter string) (n int64) {
		b.Helper()
		b.must(wire.OpMongoCount, wire.MongoWrite{On: on, Table: "orders", Do: "delete", Filter: filter}, &n)
		return n
	}
	write := func(do, filter, change string, n int64) {
		b.Helper()
		var r wire.DBResult
		b.must(wire.OpMongoWrite, wire.MongoWrite{On: on, Table: "orders", Do: do, Filter: filter, Change: change}, &r)
		if r.Changed != n {
			b.Fatalf("%s %s: %d", do, filter, r.Changed)
		}
	}
	write("update", `{"paid": true}`, `{"$set": {"paid": false, "who.name": "Bob"}}`, 60)
	write("insert", "", `[{"code": "new", "at": {"$date": "2026-01-01T00:00:00Z"}}, {"code": "new"}]`, 2)
	write("delete", `{"_id": {"$oid": "65a000000000000000000001"}}`, "", 1)
	if count(on, "{}") != 122 || count(on, `{"who.name": "Bob"}`) != 60 {
		b.Fatal(count(on, "{}"))
	}
	for _, x := range []struct{ do, filter, change, why string }{
		{"update", `{}`, `{"paid": 1}`, "$set"}, {"insert", ``, `{"$set": {}}`, "plain names"}, {"delete", ``, ``, "{} means all"}, {"delete", `{"$where": "1"}`, ``, "JavaScript"}, {"insert", ``, `{"_id": 5}`, "duplicate"}, {"eval", ``, ``, "pick what"},
	} {
		b.refused(wire.OpMongoWrite, wire.MongoWrite{On: on, Table: "orders", Do: x.do, Filter: x.filter, Change: x.change}, x.why)
	}
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on, Keep: wire.Keep{Last: 9}}, &last)
	load := wire.DBLoad{Repo: repo, Snapshot: s.New.ID, Engine: "mongo", From: on.Name, On: on}
	b.refused(wire.OpDBLoad, load, "already a database named")
	load.On.Name = "copied"
	b.must(wire.OpDBLoad, load, nil)
	b.readMongo(load.On)
	load.Over, load.Snapshot = true, last.New.ID
	b.must(wire.OpDBLoad, load, nil)
	if count(load.On, "{}") != 122 {
		b.Fatal(count(load.On, "{}"))
	}
	load.On, load.Snapshot = on, s.New.ID
	b.must(wire.OpDBLoad, load, nil)
	b.readMongo(on)
}

func TestDockerOwnBackup(t *testing.T) {
	b := newDockerBox(t)
	names := "own-pg own-old own-maria own-mysql own-mongo own-mongo3"
	b.sh(`cd /; docker rm -fv ` + names + ` >/dev/null 2>&1
docker run -d --name own-pg --network none -e POSTGRES_USER=owner -e POSTGRES_PASSWORD=x postgres:18
docker run -d --name own-old -e POSTGRES_PASSWORD=x postgres:13-alpine
docker run -d --name own-maria -e MARIADB_ROOT_PASSWORD="r'oot" mariadb:11
docker run -d --name own-mysql -e MYSQL_ROOT_PASSWORD=root mysql:8.4 --gtid-mode=ON --enforce-gtid-consistency=ON
docker run -d --name own-mongo --network none -e MONGO_INITDB_ROOT_USERNAME=ro,=ot -e MONGO_INITDB_ROOT_PASSWORD='p@s,s=1' mongo:8.0
docker run -d --name own-mongo3 mongo:3.6`)
	t.Cleanup(func() { b.sh("docker rm -fv " + names + " >/dev/null 2>&1; rm -rf /tmp/seed*; true") })
	b.soon("the databases", func() bool {
		var l []wire.DockerDBServer
		b.must(wire.OpDockerDBs, wire.DockerDBList{}, &l)
		n := 0
		for _, s := range l {
			if strings.Contains(names, s.Container) && s.Problem == "" {
				n++
			}
		}
		return n == 6
	})
	time.Sleep(6 * time.Second) // the images restart their database once
	_ = os.WriteFile("/tmp/seed.pg", []byte(seedPG), 0o600)
	_ = os.WriteFile("/tmp/seed.my", []byte(seedMy), 0o600)
	b.sh(`docker exec -i own-pg psql -v ON_ERROR_STOP=1 -U owner -d postgres < /tmp/seed.pg; docker exec -i own-old psql -v ON_ERROR_STOP=1 -U postgres < /tmp/seed.pg
docker exec -i own-maria mariadb -uroot -p"r'oot" --default-character-set=utf8mb4 < /tmp/seed.my; docker exec -i own-mysql mysql -uroot -proot --default-character-set=utf8mb4 < /tmp/seed.my`)
	b.ownWays(wire.DockerDBRef{Container: "own-pg", Name: "my shop"}, "pg", 2)
	b.ownWays(wire.DockerDBRef{Container: "own-old", Name: "my shop"}, "pg", 2)
	b.ownWays(wire.DockerDBRef{Container: "own-maria", Name: "my shop"}, "mysql", 3)
	b.ownWays(wire.DockerDBRef{Container: "own-mysql", Name: "my shop"}, "mysql", 3)
	for n, sh := range map[string]string{"own-mongo": "mongosh -u ro,=ot -p p@s,s=1", "own-mongo3": "mongo"} {
		b.sh("docker exec -i " + n + " " + sh + " --quiet --eval \"$(cat <<'JS'\n" + seedMongo + "\nJS\n)\"")
		b.mongoWays(wire.DockerDBRef{Container: n, Name: "shop"})
	}
	// MongoDB's own tools read the same files.
	var s wire.DBSaved
	repo := boxRepo
	repo.URL += "-db"
	on := wire.DockerDBRef{Container: "own-mongo", Name: "shop"}
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on}, &s)
	rs, err := b.a.restic(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Output(context.Background(), "restore", s.New.ID+":"+b.a.ownDumps()+"/mongo", "--target", "/tmp/seed-m"); err != nil {
		t.Fatal(err)
	}
	b.sh(`docker cp /tmp/seed-m own-mongo:/tmp/shop; docker exec own-mongo mongorestore --authenticationDatabase admin -u ro,=ot -p p@s,s=1 --db theirs /tmp/shop 2>&1`)
	on.Name = "theirs"
	b.readMongo(on)
	// A login that can't make databases says so, and leaves the live one alone.
	b.sh(`docker exec own-old psql -U postgres -c "CREATE ROLE weak LOGIN PASSWORD 'w'" -c 'GRANT "shop app" TO weak'`)
}

func TestHostOwnBackup(t *testing.T) {
	b := newBox(t)
	_ = os.WriteFile("/tmp/seed.pg", []byte(seedPG), 0o644)
	_ = os.WriteFile("/tmp/seed.my", []byte(seedMy), 0o644)
	b.sh(`export DEBIAN_FRONTEND=noninteractive; apt-get install -y -qq postgresql mariadb-server >/dev/null 2>&1; systemctl start postgresql mariadb
id mongodb >/dev/null 2>&1 || useradd -r -M mongodb
systemctl stop mongod 2>/dev/null; rm -rf /var/lib/mongodb; mkdir -p /var/lib/mongodb; chown mongodb /var/lib/mongodb
systemd-run -q --collect --unit=mongod -p User=mongodb /usr/local/bin/mongod --dbpath /var/lib/mongodb --bind_ip 127.0.0.1
cd /; runuser -u postgres -- psql -qX -c 'DROP DATABASE IF EXISTS "my shop"' -c 'DROP DATABASE IF EXISTS "copy of it"' -c 'DROP ROLE IF EXISTS "shop app"'
runuser -u postgres -- psql -qX -v ON_ERROR_STOP=1 -f /tmp/seed.pg
mariadb -e 'DROP DATABASE IF EXISTS ` + "`copy of it`" + `'; mariadb --default-character-set=utf8mb4 < /tmp/seed.my`)
	t.Cleanup(func() { b.sh("systemctl stop mongod; rm -f /root/.my.cnf") })
	const pg, my, mongo = "pg:/var/run/postgresql/.s.PGSQL.5432", "mysql:/run/mysqld/mysqld.sock", "mongo:27017"
	on := func(c, n string) wire.DockerDBRef { return wire.DockerDBRef{Host: true, Container: c, Name: n} }
	b.ownWays(on(pg, "my shop"), "pg", 2)
	b.ownWays(on(my, "my shop"), "mysql", 3)
	b.soon("MongoDB", func() bool { _, err := b.call(wire.OpDockerDBTables, on(mongo, "shop"), nil); return err == nil })
	var r wire.DBResult
	b.must(wire.OpMongoWrite, wire.MongoWrite{On: on(mongo, "shop"), Table: "orders", Do: "insert", Change: `{"_id": 1, "x": 5}`}, &r)
	var s wire.DBSaved
	repo := boxRepo
	repo.URL += "-db"
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on(mongo, "shop")}, &s)
	b.must(wire.OpMongoWrite, wire.MongoWrite{On: on(mongo, "shop"), Table: "orders", Do: "drop"}, nil)
	b.must(wire.OpDBLoad, wire.DBLoad{Repo: repo, Snapshot: s.New.ID, Engine: "mongo", From: "shop", On: on(mongo, "back")}, nil)
	if n := b.mongoPage(on(mongo, "back"), wire.DBRows{Table: "orders"}); len(n.Rows) != 1 {
		t.Fatalf("%+v", n)
	}

	// With a login of its own over the port, whose name has rights to make
	// databases; the password is on no command line.
	b.sh(`cd /; runuser -u postgres -- psql -qX -c 'ALTER ROLE "shop app" CREATEDB'`)
	app := on(pg, "my shop")
	app.Login = &wire.DBLogin{User: "shop app", Password: "pw", Source: "postgres"}
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: app}, &s)
	load := wire.DBLoad{Repo: repo, Snapshot: s.New.ID, Engine: "pg", From: "my shop", On: app}
	load.On.Name = "third"
	defer b.sh(`cd /; runuser -u postgres -- psql -qX -c 'DROP DATABASE IF EXISTS third'`)
	b.must(wire.OpDBLoad, load, nil)
	// A root password in a file of the client must not get in the way.
	b.sh(`printf '[client]\npassword=wrong\n[mysqldump]\npassword=wrong\n' > /root/.my.cnf`)
	b.must(wire.OpDBSave, wire.DBSave{Repo: repo, On: on(my, "my shop")}, &s)

	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeWatch}, nil)
	defer b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeManage}, nil)
	b.refused(wire.OpDBSave, wire.DBSave{Repo: repo, On: on(my, "my shop")}, "watch-only")
	b.refused(wire.OpDBWrite, wire.DockerDBSQL{On: on(my, "my shop"), SQL: "DELETE FROM items"}, "watch-only")
}

// A Compose app with MongoDB in it comes back on an empty server, with the
// users that were made later.
func TestDockerMongoApp(t *testing.T) {
	b := newDockerBox(t)
	down := `cd /opt/docs 2>/dev/null && docker compose down -v >/dev/null 2>&1; cd /; rm -rf /opt/docs /var/lib/iwos-agent/docker/docs`
	b.sh(down + `; mkdir -p /opt/docs; cat > /opt/docs/compose.yml <<'YML'
services:
  mongo:
    image: mongo:8.0
    environment: { MONGO_INITDB_ROOT_USERNAME: root, MONGO_INITDB_ROOT_PASSWORD: pw }
    volumes: ['mongo:/data/db']
volumes:
  mongo:
YML
cd /opt/docs && docker compose up -d 2>&1`)
	t.Cleanup(func() { b.sh(down + "; true") })
	js := func(login, text string) string {
		return b.sh("docker exec -i docs-mongo-1 mongosh " + login + " --quiet --eval \"$(cat <<'JS'\n" + text + "\nJS\n)\"")
	}
	s, err := readyMongo(context.Background(), "docs", "mongo")
	if err != nil {
		t.Fatal(err)
	}
	s.done()
	js("-u root -p pw", seedMongo+`d.createUser({user:'app',pwd:'app-pw',roles:['readWrite']})`)
	var in wire.DockerInfo
	b.must(wire.OpDockerInfo, wire.DockerRef{Project: "docs"}, &in)
	var r wire.DockerBackupResult
	log := b.must(wire.OpDockerBackup, wire.DockerBackup{Repo: boxRepo, Spec: in.Suggest, Keep: wire.Keep{Last: 3}}, &r)
	if len(r.Detail.DBs) != 1 || r.Detail.DBs[0].Engine != "mongo" || len(r.Detail.Volumes) != 0 || strings.Contains(log, "Warning") {
		t.Fatalf("%+v\n%s", r.Detail, log)
	}
	on := wire.DockerDBRef{Project: "docs", Container: "docs-mongo-1", Name: "shop"}
	b.must(wire.OpMongoWrite, wire.MongoWrite{On: on, Table: "orders", Do: "drop"}, nil)
	b.must(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Data: true}, nil)
	b.readMongo(on)
	b.sh(down)
	if log = b.must(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Files: true, Data: true, New: true}, nil); strings.Contains(log, "Warning") {
		t.Fatal(log)
	}
	b.readMongo(on)
	if n := js("'mongodb://app:app-pw@localhost/shop'", "db.orders.countDocuments()"); n != "121" {
		t.Fatal(n)
	}
}
