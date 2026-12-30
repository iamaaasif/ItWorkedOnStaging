//go:build box

package agent

import (
	"strings"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// What keeps databases of each kind busy, from what they keep themselves.
func TestDockerSlow(t *testing.T) {
	b := newDockerBox(t)
	names := "slow-pg13 slow-pg18 slow-bare slow-mysql slow-maria slow-mongo8 slow-mongo44 slow-mongo36"
	b.sh(`cd /; docker rm -fv ` + names + ` >/dev/null 2>&1
docker run -d --name slow-pg13 -e POSTGRES_PASSWORD=x postgres:13-alpine -c shared_preload_libraries=pg_stat_statements
docker run -d --name slow-pg18 -e POSTGRES_PASSWORD=x postgres:18 -c shared_preload_libraries=pg_stat_statements
docker run -d --name slow-bare -e POSTGRES_PASSWORD=x postgres:18
docker run -d --name slow-mysql -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=blog mysql:8.4
docker run -d --name slow-maria -e MARIADB_ROOT_PASSWORD=root -e MARIADB_DATABASE=blog mariadb:11
docker run -d --name slow-mongo8 mongo:8.0 --slowms 0
docker run -d --name slow-mongo44 mongo:4.4 --slowms 0
docker run -d --name slow-mongo36 mongo:3.6 --slowms 0`)
	t.Cleanup(func() { b.sh("docker rm -fv " + names + " >/dev/null 2>&1; true") })
	b.sh(`up() { for i in $(seq 90); do docker exec "$@" >/dev/null 2>&1 && return; sleep 1; done; echo "$1 $2 isn't up"; exit 1; }
for c in slow-pg13 slow-pg18 slow-bare; do up $c psql -h 127.0.0.1 -U postgres -c 'select 1'; docker exec $c psql -U postgres -c 'CREATE TABLE people(name text)' >/dev/null; done
for c in slow-pg13 slow-pg18; do docker exec $c psql -U postgres -c 'CREATE EXTENSION pg_stat_statements' -c "SELECT count(*), pg_sleep(0.2) FROM people WHERE name='Secret Ann'" >/dev/null; done
docker exec -d slow-pg18 psql -U postgres -c 'SELECT pg_sleep(61)'
up slow-mysql mysql -h127.0.0.1 -proot blog -e 'select 1'; up slow-maria mariadb -h127.0.0.1 -proot blog -e 'select 1'
docker exec slow-mysql mysql -proot blog -e "CREATE TABLE people(name text); INSERT INTO people VALUES('Secret Ann'),('b'); SELECT *, sleep(0.1) FROM people WHERE name='Secret Ann'" >/dev/null 2>&1
docker exec -d slow-mysql mysql -proot blog -e 'SELECT sleep(61)'
for c in slow-mongo44 slow-mongo36; do up $c mongo --quiet --eval 1; docker exec $c mongo --quiet shop --eval 'db.people.insertMany([{name:"Secret Ann",n:5},{name:"b",n:7}]); for (i=0;i<3;i++) db.people.find({name:"Secret Ann"+i, n:{$gt:i}, ref:{$ne:ObjectId()}}).sort({n:-1}).toArray(); db.people.find({name:{$in:Array.from({length:300},function(){return "Secret"+new Array(20).join("y")})}}).toArray(); db.people.update({name:"Secret Ann"},{$set:{n:8}})' >/dev/null; done
up slow-mongo8 mongosh --quiet --eval 1; docker exec slow-mongo8 mongosh --quiet shop --eval 'db.people.insertMany([{name:"Secret Ann",n:5},{name:"b",n:7}]); for (i=0;i<3;i++) db.people.find({name:"Secret Ann"+i, n:{$gt:i}, ref:{$ne:ObjectId()}}).sort({n:-1}).toArray(); db.people.find({name:{$in:Array.from({length:300},function(){return "Secret"+new Array(20).join("y")})}}).toArray(); db.people.updateOne({name:"Secret Ann"},{$set:{n:8}})' >/dev/null`)
	see := func(c, name string) *wire.DBSlow {
		t.Helper()
		var v wire.DBSlow
		b.must(wire.OpDockerDBSlow, wire.DockerDBRef{Container: c, Name: name}, &v)
		for _, q := range v.Queries {
			t.Logf("%s: %+v", c, q)
			if strings.Contains(q.Query, "Secret") {
				t.Errorf("%s shows what was searched for: %s", c, q.Query)
			}
		}
		t.Logf("%s: %+v", c, v.Running)
		return &v
	}
	find := func(v *wire.DBSlow, text string) wire.DBSlowQuery {
		t.Helper()
		for _, q := range v.Queries {
			if strings.Contains(q.Query, text) {
				return q
			}
		}
		t.Errorf("no %q in the list", text)
		return wire.DBSlowQuery{}
	}
	for _, c := range []string{"slow-pg13", "slow-pg18"} {
		if q := find(see(c, "postgres"), "FROM people WHERE name="); q.Calls != 1 || q.Avg < 200 || q.Avg > 5000 || q.Max < 200 || q.Read != -1 {
			t.Errorf("%s: %+v", c, q)
		}
	}
	if v := see("slow-pg18", "postgres"); len(v.Running) != 1 || !strings.Contains(v.Running[0].Query, "pg_sleep(61)") || v.Running[0].User != "postgres" {
		t.Errorf("%+v", v.Running)
	}
	if v := see("slow-bare", "postgres"); len(v.Queries) > 0 || !strings.Contains(v.Missing, "shared_preload_libraries") {
		t.Errorf("%+v", v)
	}
	b.sh(`docker exec slow-bare psql -U postgres -c 'CREATE EXTENSION pg_stat_statements'`)
	if v := see("slow-bare", "postgres"); !strings.Contains(v.Missing, "doesn't load it") {
		t.Errorf("%+v", v)
	}
	v := see("slow-mysql", "blog")
	if q := find(v, "FROM `people` WHERE NAME"); q.Avg < 100 || q.Read != 2 || q.Rows != 1 || q.Note == "" {
		t.Errorf("%+v", q)
	}
	if len(v.Running) != 1 || v.Running[0].Query != "SELECT sleep(61)" {
		t.Errorf("%+v", v.Running)
	}
	if v := see("slow-maria", "blog"); !strings.Contains(v.Missing, "performance_schema=ON") {
		t.Errorf("%+v", v)
	}
	if v := see("slow-mongo36", "shop"); !strings.Contains(v.Missing, "setProfilingLevel") {
		t.Errorf("%+v", v)
	}
	b.sh(`docker exec slow-mongo36 mongo --quiet shop --eval 'db.setProfilingLevel(2); for (i=0;i<3;i++) db.people.find({name:"Secret Ann"+i, n:{$gt:i}, ref:{$ne:ObjectId()}}).sort({n:-1}).toArray(); db.setProfilingLevel(0)'`)
	for _, c := range []string{"slow-mongo36", "slow-mongo44", "slow-mongo8"} {
		if q := find(see(c, "shop"), "shop.people find"); q.Calls != 3 || q.Read != 2 || q.Note == "" || !strings.Contains(q.Query, "name: ?") {
			t.Errorf("%s: %+v", c, q)
		}
		if c != "slow-mongo36" { // one of 9 KB
			find(see(c, "shop"), "name: {$in: [?]}")
		}
	}
}
