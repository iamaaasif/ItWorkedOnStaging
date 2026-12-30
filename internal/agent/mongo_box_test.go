//go:build box

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// seedMongo is for the shells of all versions.
const seedMongo = `d=db.getSiblingDB('shop');
for (i=1;i<=120;i++) d.orders.insertOne({_id:i, code:'ORD-'+i, total:i+0.5, paid:i%2==0, at:new Date(Date.UTC(2026,0,1+i%3,5)), who:{name:'Ann '+i, tags:['a','b']}});
d.orders.insertOne({_id:ObjectId('65a000000000000000000001'), code:'(odd) $1', nothing:null, big:new Array(9001).join('é'), odd:1});
d.orders.createIndex({code:1});
d.createView('paid','orders',[{$match:{paid:true}}]);
many={}; for (i=0;i<80;i++) many['f'+i]=i; d.wide.insertOne(many);
for (i=0;i<30;i++) d.heavy.insertOne({_id:i, x:new Array(1024*1024).join('x')});`

func (b box) mongoPage(on wire.DockerDBRef, q wire.DBRows) *wire.DBResult {
	b.Helper()
	var r wire.DBResult
	b.must(wire.OpDockerDBRows, wire.DockerDBRows{On: on, Rows: q}, &r)
	return &r
}

// readMongo goes through what seedMongo made.
func (b box) readMongo(on wire.DockerDBRef) {
	b.Helper()
	var l []wire.DBTable
	b.must(wire.OpDockerDBTables, on, &l)
	names := ""
	for _, x := range l {
		names += x.Name + " "
		if x.Name == "orders" && (x.Rows != 121 || x.Bytes == 0) || x.View != (x.Name == "paid") {
			b.Fatalf("%+v", x)
		}
	}
	if names != "heavy orders paid wide " {
		b.Fatal(names)
	}
	get := func(r *wire.DBResult, row int, col string) string {
		b.Helper()
		for i, n := range r.Columns {
			if n == col && row < len(r.Rows) && r.Rows[row][i] != nil {
				return *r.Rows[row][i]
			}
		}
		return "-"
	}
	r := b.mongoPage(on, wire.DBRows{Table: "orders"})
	if len(r.Rows) != 50 || !r.More || get(r, 0, "_id") != "1" || get(r, 0, "total") != "1.5" || get(r, 0, "paid") != "false" || get(r, 0, "at") != "2026-01-02T05:00:00Z" ||
		get(r, 0, "who") != `{"name":"Ann 1","tags":["a","b"]}` || !r.Schema[0].Key {
		b.Fatalf("%v %v", r.Columns, get(r, 0, "who"))
	}
	r = b.mongoPage(on, wire.DBRows{Table: "orders", Offset: 100})
	if len(r.Rows) != 21 || r.More || get(r, 20, "_id") != "65a000000000000000000001" || get(r, 20, "nothing") != "null" || get(r, 20, "paid") != "-" || !strings.HasSuffix(get(r, 20, "big"), "…") {
		b.Fatalf("%d %v", len(r.Rows), get(r, 20, "nothing"))
	}
	for _, x := range []struct {
		q    wire.DBRows
		n    int
		code string
	}{
		{wire.DBRows{Column: "code", Find: "ord-12", Sort: "code"}, 2, "ORD-12"},
		{wire.DBRows{Column: "code", Find: "(ODD) $1"}, 1, "(odd) $1"},
		{wire.DBRows{Column: "_id", Find: "65a000000000000000000001"}, 1, "(odd) $1"},
		{wire.DBRows{Column: "_id", Find: "7"}, 1, "ORD-7"}, {wire.DBRows{Column: "total", Find: "7.5"}, 1, "ORD-7"},
		{wire.DBRows{Column: "at", Find: "2026-01-01"}, 40, "ORD-3"}, {wire.DBRows{Column: "who.name", Find: "ann 119"}, 1, "ORD-119"},
		{wire.DBRows{Filter: `{"paid": true, "total": {"$gt": 118}}`, Sort: "total", Desc: true}, 2, "ORD-120"},
		{wire.DBRows{Filter: `{"paid": true}`, Column: "code", Find: "20"}, 2, "ORD-20"},
		{wire.DBRows{Filter: `{"_id": {"$oid": "65a000000000000000000001"}}`}, 1, "(odd) $1"},
	} {
		x.q.Table = "orders"
		if r := b.mongoPage(on, x.q); len(r.Rows) != x.n || get(r, 0, "code") != x.code {
			b.Fatalf("%+v: %d, %s", x.q, len(r.Rows), get(r, 0, "code"))
		}
	}
	if r := b.mongoPage(on, wire.DBRows{Table: "paid"}); len(r.Rows) != 50 || !r.More {
		b.Fatal(len(r.Rows))
	}
	if r := b.mongoPage(on, wire.DBRows{Table: "wide"}); len(r.Columns) != 61 || !strings.Contains(get(r, 0, "other fields"), "f79") {
		b.Fatal(len(r.Columns))
	}
	// Big documents come a few at a time, and the next page goes on from there.
	r = b.mongoPage(on, wire.DBRows{Table: "heavy"})
	if n := len(r.Rows); n < 5 || n > 12 || !r.More {
		b.Fatal(n)
	}
	for _, x := range []struct {
		q   wire.DBRows
		why string
	}{
		{wire.DBRows{Table: "orders", Filter: `{"$where": "sleep(1)"}`}, "JavaScript"},
		{wire.DBRows{Table: "orders", Filter: `{"$or": [{"a": 1}, {"$expr": {"$function": {"body": "x", "args": [], "lang": "js"}}}]}`}, "JavaScript"},
		{wire.DBRows{Table: "orders", Filter: `{paid: true}`}, "quotes"}, {wire.DBRows{Table: "orders", Sort: "$x"}, "field"},
		{wire.DBRows{Table: "nope"}, "isn't there"}, {wire.DBRows{Table: "$cmd"}, "collection"},
	} {
		b.refused(wire.OpDockerDBRows, wire.DockerDBRows{On: on, Rows: x.q}, x.why)
	}
	b.refused(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: "SELECT 1"}, "SQL")
}

func TestDockerMongo(t *testing.T) {
	b := newDockerBox(t)
	b.sh(`cd /; docker rm -fv mongo-new mongo-old mongo-open >/dev/null 2>&1
docker run -d --name mongo-new --network none -e MONGO_INITDB_ROOT_USERNAME=ro,=ot -e MONGO_INITDB_ROOT_PASSWORD='p@s,s=1' mongo:8.0
docker run -d --name mongo-old -e MONGO_INITDB_ROOT_USERNAME=root -e MONGO_INITDB_ROOT_PASSWORD=pw mongo:3.6
docker run -d --name mongo-open mongo:4.4 --replSet rs0`)
	t.Cleanup(func() { b.sh("docker rm -fv mongo-new mongo-old mongo-open >/dev/null 2>&1; true") })
	list := func(logins map[string]*wire.DBLogin) map[string]wire.DockerDBServer {
		var l []wire.DockerDBServer
		b.must(wire.OpDockerDBs, wire.DockerDBList{Logins: logins}, &l)
		out := map[string]wire.DockerDBServer{}
		for _, s := range l {
			out[s.Container] = s
		}
		return out
	}
	b.soon("MongoDB", func() bool {
		l := list(nil)
		return l["mongo-new"].Problem == "" && l["mongo-old"].Problem == "" && l["mongo-open"].Problem != "the database doesn't answer" && len(l) >= 3
	})
	time.Sleep(4 * time.Second) // the image restarts it once after making the user
	b.sh(`docker exec mongo-open mongo --quiet --eval 'rs.initiate({_id:"rs0",members:[{_id:0,host:"localhost:27017"}]})'; sleep 5`)
	for n, sh := range map[string]string{"mongo-new": "mongosh -u ro,=ot -p p@s,s=1", "mongo-old": "mongo -u root -p pw", "mongo-open": "mongo"} {
		b.sh("docker exec -i " + n + " " + sh + " --quiet --eval \"$(cat <<'JS'\n" + seedMongo + "\nJS\n)\"")
		s := list(nil)[n]
		if s.Engine != "mongo" || s.Problem != "" || s.Databases[0].Name != "shop" || s.Databases[0].Bytes == 0 || !strings.Contains("8.0 3.6 4.4", s.Version[:3]) {
			t.Fatalf("%+v", s)
		}
		b.readMongo(wire.DockerDBRef{Container: n, Name: "shop"})
	}
	// A login of its own, right and wrong.
	if s := list(map[string]*wire.DBLogin{"mongo-new": {User: "ro,=ot", Password: "wrong"}})["mongo-new"]; !s.Locked || !strings.Contains(s.Problem, "Authentication failed") {
		t.Fatalf("%+v", s)
	}
}

// Databases that somebody installed on the server, without Docker.
func TestHostDatabases(t *testing.T) {
	b := newBox(t)
	b.sh(`export DEBIAN_FRONTEND=noninteractive; apt-get install -y -qq postgresql mariadb-server >/dev/null 2>&1; systemctl start postgresql mariadb
pg_lsclusters -h | grep -q second || pg_createcluster --start $(ls /etc/postgresql | head -1) second >/dev/null
id mongodb >/dev/null 2>&1 || useradd -r -M mongodb
systemctl stop mongod mongo-locked 2>/dev/null; rm -rf /var/lib/mongodb /var/lib/mongo-locked; mkdir -p /var/lib/mongodb /var/lib/mongo-locked; chown mongodb /var/lib/mongodb /var/lib/mongo-locked
systemd-run -q --collect --unit=mongod -p User=mongodb /usr/local/bin/mongod --dbpath /var/lib/mongodb --bind_ip 127.0.0.1
systemd-run -q --collect --unit=mongo-locked -p User=mongodb /usr/local/bin/mongod --dbpath /var/lib/mongo-locked --port 27018 --auth --nounixsocket
runuser -u postgres -- psql -qXc 'DROP DATABASE IF EXISTS "my shop"' -c 'DROP DATABASE IF EXISTS "copy of it"' -c "DROP DATABASE IF EXISTS crm" -c "DROP ROLE IF EXISTS app" -c "CREATE ROLE app LOGIN PASSWORD 'app-pw'" -c "CREATE DATABASE crm OWNER app"
runuser -u postgres -- psql -qX crm -c "CREATE TABLE people(id int primary key, name text)" -c "INSERT INTO people VALUES (1,'Ann'),(2,'Bob')" -c "ALTER TABLE people OWNER TO app"
mariadb -e 'SET sql_mode="ANSI_QUOTES"; DROP DATABASE IF EXISTS "my shop"; DROP DATABASE IF EXISTS "copy of it"'
mariadb -e "DROP DATABASE IF EXISTS blog; CREATE DATABASE blog; CREATE TABLE blog.posts(id int primary key, body text); CREATE TABLE blog.odd(x int); INSERT INTO blog.posts VALUES (1,'a'),(2,'b')"`)
	t.Cleanup(func() {
		b.sh("systemctl stop mongod mongo-locked; pg_dropcluster --stop $(ls /etc/postgresql | head -1) second")
	})
	const pg, pg2, my, open, locked = "pg:/var/run/postgresql/.s.PGSQL.5432", "pg:/var/run/postgresql/.s.PGSQL.5433", "mysql:/run/mysqld/mysqld.sock", "mongo:27017", "mongo:27018"
	list := func(logins map[string]*wire.DBLogin) map[string]wire.DockerDBServer {
		var l []wire.DockerDBServer
		b.must(wire.OpHostDBs, wire.DockerDBList{Logins: logins}, &l)
		out := map[string]wire.DockerDBServer{}
		for _, s := range l {
			out[s.Container] = s
		}
		return out
	}
	b.soon("all of them", func() bool {
		l := list(nil)
		return l[open].Problem == "" && l[open].Container != "" && l[locked].Locked
	})
	l := list(nil)
	if len(l) != 5 || l[pg].Problem != "" || l[pg2].Problem != "" || l[my].Problem != "" || l[pg].Databases[0].Name != "crm" || !strings.Contains(l[my].Version, "Maria") || l[open].Version == "" {
		t.Fatalf("%+v", l)
	}

	// Reading works, also on a watch-only server, and writing doesn't.
	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeWatch}, nil)
	defer b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeManage}, nil)
	on := wire.DockerDBRef{Host: true, Container: pg, Name: "crm"}
	if r := b.mongoPage(on, wire.DBRows{Table: "people", Sort: "id", Desc: true}); len(r.Rows) != 2 || *r.Rows[0][1] != "Bob" {
		t.Fatalf("%+v", r)
	}
	b.refused(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: "WITH x AS (DELETE FROM people RETURNING 1) SELECT * FROM x"}, "read-only")
	blog := wire.DockerDBRef{Host: true, Container: my, Name: "blog"}
	if r := b.mongoPage(blog, wire.DBRows{Table: "posts"}); len(r.Rows) != 2 {
		t.Fatalf("%+v", r)
	}
	if _, err := inDB(context.Background(), blog, looking[any]{sql: sessionWrites}); err != nil {
		t.Fatal(err)
	}

	// PostgreSQL with a user of its own, who only gets in over the port.
	app := &wire.DBLogin{User: "app", Password: "app-pw", Source: "crm"}
	if s := list(map[string]*wire.DBLogin{pg: app})[pg]; s.Problem != "" {
		t.Fatalf("%+v", s)
	}
	on.Login = app
	var who wire.DBResult
	b.must(wire.OpDockerDBQuery, wire.DockerDBSQL{On: on, SQL: "SELECT current_user"}, &who)
	if *who.Rows[0][0] != "app" {
		t.Fatal(*who.Rows[0][0])
	}
	on.Login = &wire.DBLogin{User: "app", Password: "wrong"}
	b.refused(wire.OpDockerDBTables, on, "password authentication failed")

	// MariaDB whose root has a password, as CyberPanel sets it up.
	b.sh(`mariadb -e "ALTER USER root@localhost IDENTIFIED BY 'it''s'"`)
	defer b.sh(`mariadb -uroot -p"it's" -e "ALTER USER root@localhost IDENTIFIED VIA unix_socket"; rm -rf /etc/cyberpanel/mysqlPassword /root/.my.cnf`)
	if s := list(nil)[my]; !s.Locked {
		t.Fatalf("%+v", s)
	}
	b.sh(`mkdir -p /etc/cyberpanel; echo "it's" > /etc/cyberpanel/mysqlPassword`)
	if s := list(nil)[my]; s.Problem != "" {
		t.Fatalf("%+v", s)
	}
	b.sh(`rm /etc/cyberpanel/mysqlPassword; printf '[mysqldump]\npassword=no\n[client]\nuser=root\npassword="it'"'"'s"\n' > /root/.my.cnf`)
	if s := list(nil)[my]; s.Problem != "" {
		t.Fatalf("%+v", s)
	}

	// MongoDB with users: one that can read everything, one only its database.
	ctx := context.Background()
	c, done, err := openMongo(ctx, dbWay{d: &insideDialer{tcp: "127.0.0.1:27018", most: 1 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	user := func(db, name, pw, role string) {
		t.Helper()
		if _, err := c.run(ctx, db, mongoDoc(`{"createUser": "`+name+`", "pwd": "`+pw+`", "roles": ["`+role+`"]}`)); err != nil {
			t.Fatal(err)
		}
	}
	user("admin", "root", "root-pw", "root")
	if err := c.login(ctx, "admin", wire.DBLogin{User: "root", Password: "root-pw"}, true); err != nil {
		t.Fatal(err)
	}
	user("shop", "reader", "read-pw", "read")
	for _, x := range []string{`{"insert": "things", "documents": [{"_id": 1, "name": "x"}]}`, `{"insert": "more", "documents": [{"_id": 1}]}`} {
		if _, err := c.run(ctx, "shop", mongoDoc(x)); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []wire.DBLogin{{User: "root", Password: "root-pw"}, {User: "reader", Password: "read-pw", Source: "shop"}} {
		s := list(map[string]*wire.DBLogin{locked: &x})[locked]
		if s.Problem != "" || s.Databases[0].Name != "shop" {
			t.Fatalf("%+v", s)
		}
		shop := wire.DockerDBRef{Host: true, Container: locked, Name: "shop", Login: &x}
		var l []wire.DBTable
		b.must(wire.OpDockerDBTables, shop, &l)
		if len(l) != 2 || l[1].Rows != 1 || len(b.mongoPage(shop, wire.DBRows{Table: "things"}).Rows) != 1 {
			t.Fatalf("%+v", l)
		}
	}
	if s := list(map[string]*wire.DBLogin{locked: {User: "reader", Password: "read-pw"}})[locked]; !s.Locked {
		t.Fatalf("%+v", s)
	}

	// Somebody's own socket in /tmp gets no login.
	b.sh(`id eve >/dev/null 2>&1 || useradd -m eve; systemd-run -q --collect --unit=eve -p User=eve python3 -c "import socket,time;s=socket.socket(socket.AF_UNIX);s.bind('/tmp/mysql.sock');s.listen();time.sleep(600)"; sleep 1; test -S /tmp/mysql.sock`)
	defer b.sh("systemctl stop eve; rm -f /tmp/mysql.sock")
	if l := list(nil); len(l) != 5 {
		t.Fatalf("%+v", l)
	}
	if s := b.a.survey(ctx); !strings.Contains(strings.Join(func() (n []string) {
		for _, d := range s.Databases {
			n = append(n, d.Engine+" "+d.Name)
		}
		return
	}(), ","), "mongo MongoDB on port 27017") {
		t.Fatalf("%+v", s.Databases)
	}
}
