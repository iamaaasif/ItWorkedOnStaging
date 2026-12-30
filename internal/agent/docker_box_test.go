//go:build box

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// newDockerBox needs test/docker.sh, which brings a stand-in app's images.
func newDockerBox(t *testing.T) box {
	if os.Getenv("IWOS_DOCKER") == "" {
		t.Skip("only with test/docker.sh")
	}
	b := newBox(t)
	b.must(wire.OpDockerInstall, struct{}{}, nil)
	if _, err := run(context.Background(), "docker", "inspect", "registry"); err != nil {
		b.sh("docker load -q -i /root/images.tar && docker run -d --name registry --restart always -p 127.0.0.1:5000:5000 registry:2 && sleep 2 && for i in $(docker images --format '{{.Repository}}:{{.Tag}}' | grep ^127.0.0.1:5000/); do docker push -q $i && docker rmi $i || exit 1; done")
	}
	return b
}

const shopDir = "/opt/shop"

// freshShop starts the stand-in app by hand, as a server had it before the panel.
func (b box) freshShop(version string) {
	b.sh("bash /root/docker/start.sh " + version)
	b.shopIs(version)
}

func shop() (out struct {
	Version, Greeting string
	Notes             int
}) {
	res, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://127.0.0.1:4000/")
	if err != nil {
		return
	}
	defer res.Body.Close()
	d, _ := io.ReadAll(res.Body)
	_ = json.Unmarshal(d, &out)
	return
}

func (b box) shopIs(version string) {
	b.Helper()
	b.soon("version "+version, func() bool { return shop().Version == version })
}

func (b box) shopSQL(q string) string {
	b.Helper()
	return b.sh(`docker exec shop-postgres-1 psql -U shop -d shop -Atc "` + q + `"`)
}

func (b box) shopSpec() wire.DockerSpec {
	b.Helper()
	var in wire.DockerInfo
	b.must(wire.OpDockerInfo, wire.DockerRef{Project: "shop"}, &in)
	s := in.Suggest
	s.Health, s.HealthSecs = "http://127.0.0.1:4000/health", 14
	return s
}

func TestDockerExisting(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	b.sh("docker rm -f lonely 2>/dev/null; docker run -d --name lonely registry:2")

	var l wire.DockerList
	b.must(wire.OpDockerList, struct{}{}, &l)
	if !l.Compose || len(l.Apps) != 1 || l.Apps[0].Dir != shopDir || len(l.Apps[0].Containers) != 3 || len(l.Others) != 2 {
		t.Fatalf("%+v", l)
	}
	var in wire.DockerInfo
	b.must(wire.OpDockerInfo, wire.DockerRef{Project: "shop"}, &in)
	s := in.Suggest
	if in.Problem != "" || in.Version != "1.0" || s.VersionVar != "SHOP_TAG" || value(s.Vars, "SHOP_REGISTRY") != "127.0.0.1:5000/shop" || s.Migrate != "migrate" {
		t.Fatalf("%+v", in)
	}
	if !slices.Equal(in.Databases, []string{"postgres"}) {
		t.Fatalf("%+v", in.Databases)
	}
	// Memory shows, and what Docker says of one container comes through.
	if c := l.Apps[0].Containers; !slices.ContainsFunc(c, func(c wire.DockerContainer) bool { return c.Memory > 1<<20 && slices.Contains(c.Ports, 4000) }) {
		t.Fatalf("%+v", c)
	}
	started := func(n string) string { return b.sh("docker inspect -f '{{.State.StartedAt}}' " + n) }
	api, worker := started("shop-api-1"), started("shop-worker-1")
	b.must(wire.OpDockerAction, wire.DockerAction{DockerRef: wire.DockerRef{Project: "shop"}, Target: "api", Action: "restart"}, nil)
	if started("shop-api-1") == api || started("shop-worker-1") != worker {
		t.Fatal("not only the api restarted")
	}
	b.must(wire.OpDockerAction, wire.DockerAction{DockerRef: wire.DockerRef{Project: "shop"}, Action: "stop"}, nil)
	if n := b.sh("docker ps -q --filter label=com.docker.compose.project=shop | wc -l"); n != "0" {
		t.Fatal(n + " still run")
	}
	b.must(wire.OpDockerAction, wire.DockerAction{DockerRef: wire.DockerRef{Project: "shop"}, Action: "start"}, nil)
	b.shopIs("1.0")
	// A container of another app isn't one of this app's.
	b.refused(wire.OpDockerAction, wire.DockerAction{DockerRef: wire.DockerRef{Project: "shop"}, Target: "lonely", Action: "stop"}, "")
	b.must(wire.OpDockerAction, wire.DockerAction{Target: "lonely", Action: "stop"}, nil)
	b.sh("docker rm lonely")

	// Watch-only: everything can be read, nothing changed.
	spec := b.shopSpec()
	for op, in := range map[string]any{
		wire.OpDockerAction:  wire.DockerAction{DockerRef: wire.DockerRef{Project: "shop"}, Action: "stop"},
		wire.OpDockerDeploy:  wire.DockerDeploy{Spec: spec, Version: "1.1"},
		wire.OpDockerEnvSave: wire.DockerEnvSave{Spec: spec},
		wire.OpDockerSave:    wire.DockerFileSave{Spec: spec},
		wire.OpDockerRestore: wire.DockerRestore{},
		wire.OpDockerInstall: struct{}{},
	} {
		if wire.ReadOnly[op] {
			t.Fatalf("%s counts as read-only (%v)", op, in)
		}
	}
}

func TestDockerKeepDatabase(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	// A fixed dependency need not exist in the release registry. Another
	// project can also move its local tag while the database is running.
	b.sh(`set -eu
cd /opt/shop
export SHOP_REGISTRY=127.0.0.1:5000/shop SHOP_TAG=1.0
db=$SHOP_REGISTRY/local-db:16
docker tag pgvector/pgvector:pg16 "$db"
sed -i "s|pgvector/pgvector:pg16|$db|" compose.yml
docker compose up -d --wait postgres
docker tag "$SHOP_REGISTRY/shop-api:1.0" "$db"`)
	s := b.shopSpec()
	const snapshot = "docker inspect -f '{{.Id}} {{.State.StartedAt}}' shop-postgres-1"
	db := b.sh(snapshot)
	// A broken first release cannot be a rollback target. Its healthy
	// dependencies still have to be preserved during the repair.
	b.sh("docker stop -t 1 shop-worker-1")
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, nil)
	b.shopIs("1.1")
	for _, rel := range b.a.dockerHistory(s.Project) {
		if rel.Version == "1.0" {
			t.Fatal("broken release saved as rollback target")
		}
	}
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "Version 1.1 runs again")
	b.shopIs("1.1")
	if b.sh(snapshot) != db || b.shopSQL("SELECT count(*) FROM migrations") != "3" {
		t.Fatal("the database changed during an app deploy or recovery")
	}
}

func TestDockerDeploy(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	s := b.shopSpec()
	db := b.sh("docker inspect -f '{{.Id}} {{.State.StartedAt}}' shop-postgres-1")
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, nil)
	b.shopIs("1.1")
	if b.shopSQL("SELECT string_agg(version, ',') FROM migrations") != "1.0,1.1" {
		t.Fatal("migrations didn't run once")
	}
	if b.sh("docker inspect -f '{{.Id}} {{.State.StartedAt}}' shop-postgres-1") != db {
		t.Fatal("the database was restarted")
	}
	// A version that isn't there, one whose migration fails and one that never gets healthy.
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "9.9"}, "9.9")
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "$(id)"}, "letters, digits")
	at := b.sh("docker inspect -f '{{.State.StartedAt}}' shop-api-1")
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "3.0-nomigrate"}, "Nothing was restarted")
	if b.sh("docker inspect -f '{{.State.StartedAt}}' shop-api-1") != at {
		t.Fatal("the app was restarted")
	}
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "Version 1.1 runs again")
	b.shopIs("1.1")
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.2"}, nil)
	var in wire.DockerInfo
	b.must(wire.OpDockerInfo, s.DockerRef, &in)
	var got []string
	for _, h := range in.History {
		got = append(got, h.Version)
	}
	if in.Version != "1.2" || strings.Join(got, " ") != "1.2 1.1 1.0" || !in.History[2].Seen {
		t.Fatalf("%s %+v", in.Version, in.History)
	}
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Back: in.History[2].At}, nil)
	b.shopIs("1.0")
	if b.shopSQL("SELECT string_agg(version, ',') FROM migrations") != "1.0,1.1,2.0-broken,1.2" {
		t.Fatal("migrations ran when they should not")
	}

	// The agent is killed while containers are being replaced.
	mark := filepath.Join(b.a.dockerState("shop"), "deploying")
	b2, _ := json.Marshal(dockerMark{Spec: s, Old: merge(s.Vars, map[string]string{"SHOP_TAG": "1.0"}), New: merge(s.Vars, map[string]string{"SHOP_TAG": "2.0-broken"})})
	b.sh("cd /opt/shop && SHOP_REGISTRY=127.0.0.1:5000/shop SHOP_TAG=2.0-broken docker compose up -d")
	if err := os.WriteFile(mark, b2, 0o600); err != nil {
		t.Fatal(err)
	}
	b.a.recoverDocker(context.Background())
	b.shopIs("1.0")
	if exists(mark) {
		t.Fatal("the mark is still there")
	}

	// The version is written in .env: both have to agree afterwards.
	b.sh("echo SHOP_TAG=1.0 >> /opt/shop/.env")
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, nil)
	b.sh("grep -qx SHOP_TAG=1.1 /opt/shop/.env")
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "runs again")
	b.sh("grep -qx SHOP_TAG=1.1 /opt/shop/.env")

	// The app's own scripts run as the person they belong to.
	b.sh(`cat > /opt/shop/deploy.sh <<'X'
set -eu
test "$(id -un)" = shopper; test "$HOME" = /home/shopper; test "$SHOP_REGISTRY" = 127.0.0.1:5000/shop
mkdir -p state; cp state/current state/previous 2>/dev/null || true
export SHOP_TAG=$1; docker compose pull -q api; docker compose up -d; echo "$1" > state/current
X
echo 'bash deploy.sh "$(cat state/previous)"' > /opt/shop/rollback.sh; chown shopper: /opt/shop/*.sh; usermod -aG docker shopper; sed -i /SHOP_TAG/d /opt/shop/.env`)
	b.must(wire.OpDockerInfo, s.DockerRef, &in)
	if !slices.Contains(in.Scripts, "deploy.sh") || in.Suggest.Script != "deploy.sh" || in.Suggest.Back != "rollback.sh" {
		t.Fatalf("%+v", in)
	}
	s.Script, s.Back = "deploy.sh", "rollback.sh"
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, nil)
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.2"}, nil)
	b.shopIs("1.2")
	if b.sh("stat -c %U /opt/shop/state/current") != "shopper" {
		t.Fatal("the script ran as someone else")
	}
	b.must(wire.OpDockerInfo, s.DockerRef, &in)
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Back: in.History[1].At}, nil)
	b.shopIs("1.1")
	// Deployed from elsewhere, and then back here: the script knows that one.
	b.sh("cd /opt/shop && runuser -u shopper -- env HOME=/home/shopper SHOP_REGISTRY=127.0.0.1:5000/shop bash deploy.sh 1.0")
	var rel wire.DockerRelease
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Back: wire.DockerBefore}, &rel)
	if b.shopIs("1.1"); rel.Version != "1.1" {
		t.Fatalf("%+v", rel)
	}
	b.sh("ln -sf /root/evil.sh /opt/shop/out.sh; echo true > /root/evil.sh")
	s.Script, s.Back = "out.sh", ""
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.2"}, "leads out")
}

func TestDockerFiles(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.1")
	s := b.shopSpec()
	var e wire.DockerEnv
	b.must(wire.OpDockerEnv, s.DockerRef, &e)
	if value(e.Vars, "GREETING") != "Hello $$there" && value(e.Vars, "GREETING") != "Hello $there" {
		t.Fatalf("%+v", e.Vars)
	}
	before := b.sh("cat /opt/shop/.env")
	want := `it's "ok" $HOME #1`
	b.must(wire.OpDockerEnvSave, wire.DockerEnvSave{Spec: s, IfSum: e.Sum, Apply: true, Set: []wire.EnvVar{{Key: "GREETING", Value: want}}}, nil)
	b.soon("the greeting", func() bool { return shop().Greeting == want })
	b.sh("grep -qx '# Set by hand' /opt/shop/.env && test \"$(stat -c '%U %a' /opt/shop/.env)\" = 'shopper 640'")
	b.refused(wire.OpDockerEnvSave, wire.DockerEnvSave{Spec: s, IfSum: e.Sum, Unset: []string{"GREETING"}}, "changed on the server")
	b.must(wire.OpDockerEnv, s.DockerRef, &e)
	// One that stops the app is taken back, and so is one Compose can't use.
	b.refused(wire.OpDockerEnvSave, wire.DockerEnvSave{Spec: s, IfSum: e.Sum, Apply: true, Set: []wire.EnvVar{{Key: "CRASH", Value: "1"}}}, "taken back")
	b.refused(wire.OpDockerEnvSave, wire.DockerEnvSave{Spec: s, IfSum: e.Sum, Apply: true, Unset: []string{"DB_PASSWORD"}}, "as it was")
	if got := shop(); got.Greeting != want || got.Version != "1.1" {
		t.Fatalf("%+v", got)
	}
	b.must(wire.OpDockerEnv, s.DockerRef, &e)
	b.must(wire.OpDockerEnvSave, wire.DockerEnvSave{Spec: s, IfSum: e.Sum, Undo: e.Saves[len(e.Saves)-1], Apply: true}, nil)
	if b.sh("cat /opt/shop/.env") != before {
		t.Fatal("the first version didn't come back")
	}

	var f wire.DockerFile
	b.must(wire.OpDockerFile, s.DockerRef, &f)
	text := strings.Replace(f.Text, "ROLE: worker", "ROLE: helper", 1)
	b.refused(wire.OpDockerSave, wire.DockerFileSave{Spec: s, Text: "services: [", IfSum: f.Sum}, "as it was")
	b.refused(wire.OpDockerSave, wire.DockerFileSave{Spec: s, Text: strings.Replace(f.Text, "ROLE: worker", "ROLE: worker, CRASH: '1'", 1), IfSum: f.Sum}, "taken back")
	b.must(wire.OpDockerSave, wire.DockerFileSave{Spec: s, Text: text, IfSum: f.Sum}, nil)
	b.sh("docker logs shop-worker-1 2>&1 | grep -q '^helper 1.1 started'")
	b.shopIs("1.1")
}

func TestDockerBackup(t *testing.T) {
	b := newDockerBox(t)
	b.sh("rm -rf /tmp/restic-lock; systemctl restart s3")
	b.freshShop("1.1")
	s := b.shopSpec()
	b.shopSQL("CREATE TABLE orders(id int primary key, what text); INSERT INTO orders VALUES (1, 'a''é')")
	b.sh(`docker exec shop-postgres-1 psql -U shop -d shop -c "ALTER TABLE orders OWNER TO shop_app" -c "CREATE DATABASE extra" && curl -sfX POST 127.0.0.1:4000/note`)
	var r wire.DockerBackupResult
	log := b.must(wire.OpDockerBackup, wire.DockerBackup{Repo: boxRepo, Spec: s, Keep: wire.Keep{Last: 3}}, &r)
	if r.Detail.Version != "1.1" || len(r.Detail.DBs) != 1 || !slices.Contains(r.Detail.DBs[0].Names, "extra") || len(r.Detail.Volumes) != 1 || r.Detail.Volumes[0].Name != "shop_files" {
		t.Fatalf("%+v\n%s", r, log)
	}
	damage := func() {
		b.shopSQL("DELETE FROM orders; CREATE TABLE later(x int)")
		b.sh("curl -sfX POST 127.0.0.1:4000/note; sed -i 's/Hello/Bye/' /opt/shop/.env")
	}
	restored := func() bool {
		b.Helper()
		return b.shopSQL("SELECT concat(count(*), (SELECT count(*) FROM pg_tables WHERE tablename='later'), (SELECT tableowner FROM pg_tables WHERE tablename='orders'), max(what)) FROM orders") == "10shop_appa'é" && shop().Notes == 1
	}
	damage()
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.2"}, nil)
	b.must(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Data: true}, nil)
	if !restored() || shop().Version != "1.2" || !strings.HasPrefix(b.sh("grep GREETING /opt/shop/.env"), `GREETING="Bye`) {
		t.Fatalf("data only: %+v", shop())
	}
	b.must(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Files: true}, nil)
	b.shopIs("1.1")
	b.sh("grep -q Hello /opt/shop/.env")
	b.refused(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Files: true, Data: true, New: true}, "already in use")
	b.sh("! ls -d /var/lib/docker/volumes/*iwos* 2>/dev/null")

	// A restore that can't come up leaves what was there.
	bad := r.Detail
	bad.Version = "2.0-broken"
	damage()
	b.refused(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: bad, Files: true}, "as it did before")
	b.shopIs("1.1")
	b.sh("grep -q Bye /opt/shop/.env")

	// Another server: nothing of it is there.
	b.sh("cd /opt/shop && SHOP_REGISTRY=x SHOP_TAG=x docker compose --profile '*' down -v && rm -rf /opt/shop /var/lib/iwos-agent/docker/shop")
	b.refused(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Data: true}, "restore all of it")
	b.must(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Files: true, Data: true, New: true}, nil)
	b.shopIs("1.1")
	if !restored() {
		t.Fatalf("another server: %+v", shop())
	}
}

func TestDockerNew(t *testing.T) {
	b := newDockerBox(t)
	b.sh("cd /; docker rm -fv $(docker ps -aq --filter label=com.docker.compose.project=site) 2>/dev/null; docker volume rm site_data 2>/dev/null; rm -rf /srv/iwos/docker/site /srv/iwos/trash/.docker; true")
	text := "services:\n  web:\n    image: 127.0.0.1:5000/shop/shop-api:${TAG}\n    env_file: .env\n    ports: ['127.0.0.1:4100:4000']\n    volumes: ['data:/data']\nvolumes:\n  data:\n"
	b.refused(wire.OpDockerCreate, wire.DockerCreate{Project: "site", Compose: "services:\n  web:\n    build: .\n"}, "has no image")
	b.refused(wire.OpDockerCreate, wire.DockerCreate{Project: "site", Compose: "services: ["}, "can't read")
	b.refused(wire.OpDockerCreate, wire.DockerCreate{Project: "../x", Compose: text}, "name")
	if exists("/srv/iwos/docker/site") {
		t.Fatal("a refused app left its folder")
	}
	var in wire.DockerInfo
	b.must(wire.OpDockerCreate, wire.DockerCreate{Project: "site", Compose: text, Env: "GREETING=hi\n"}, &in)
	s := in.Suggest
	if s.VersionVar != "TAG" {
		t.Fatalf("%+v", s)
	}
	s.Health, s.HealthSecs = "http://127.0.0.1:4100/health", 14
	b.must(wire.OpDockerInfo, s.DockerRef, &in)
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "answers 503")
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.0"}, nil)
	b.must(wire.OpDockerInfo, s.DockerRef, &in)
	if len(in.History) != 1 || in.History[0].Version != "1.0" {
		t.Fatalf("failed first attempt entered history: %+v", in.History)
	}
	b.sh("curl -sf 127.0.0.1:4100/ | grep -q '\"greeting\":\"hi\"'")
	b.refused(wire.OpDockerCreate, wire.DockerCreate{Project: "site", Compose: text}, "already on this server")
	b.must(wire.OpDockerRemove, s, nil)
	b.sh("test -f /srv/iwos/trash/.docker/site-*/compose.yml && docker volume inspect site_data && ! curl -sf 127.0.0.1:4100/")
	b.refused(wire.OpDockerCreate, wire.DockerCreate{Project: "site", Compose: text}, "volumes of an earlier")
	b.refused(wire.OpDockerLogin, wire.DockerLogin{Registry: "127.0.0.1:5000", User: "-u", Password: "x"}, "enter the user name")
	b.must(wire.OpDockerLogin, wire.DockerLogin{Registry: "127.0.0.1:5000", User: "u", Password: "x"}, nil)
}

func TestDockerMySQL(t *testing.T) {
	b := newDockerBox(t)
	b.sh("rm -rf /tmp/restic-lock; systemctl restart s3; cd /; docker rm -fv $(docker ps -aq --filter label=com.docker.compose.project=blog) 2>/dev/null; docker volume rm blog_db 2>/dev/null; rm -rf /srv/iwos/docker/blog /var/lib/iwos-agent/docker/blog; true")
	var in wire.DockerInfo
	b.must(wire.OpDockerCreate, wire.DockerCreate{Project: "blog", Env: "MARIADB_ROOT_PASSWORD=r'oot\nMARIADB_DATABASE=blog\n", Compose: "services:\n  db:\n    image: mariadb:11\n    env_file: .env\n    volumes: ['db:/var/lib/mysql']\n    healthcheck: { test: [CMD, healthcheck.sh, --connect, --innodb_initialized], interval: 2s, retries: 40 }\nvolumes:\n  db:\n"}, &in)
	s := in.Suggest
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s}, nil)
	sql := func(q string) string {
		return b.sh(`docker exec blog-db-1 sh -c 'MYSQL_PWD="$MARIADB_ROOT_PASSWORD" mariadb -uroot -N blog -e "` + q + `"'`)
	}
	sql("CREATE TABLE posts(t text); INSERT INTO posts VALUES (1),(2)")
	var r wire.DockerBackupResult
	b.must(wire.OpDockerBackup, wire.DockerBackup{Repo: boxRepo, Spec: s, Keep: wire.Keep{Last: 3}}, &r)
	sql("DROP TABLE posts")
	b.must(wire.OpDockerRestore, wire.DockerRestore{Repo: boxRepo, Snapshot: r.New.ID, Detail: r.Detail, Data: true}, nil)
	if sql("SELECT count(*) FROM posts") != "2" {
		t.Fatal("the posts didn't come back")
	}
}

// A script's exit status cannot prove it replaced the whole project.
func TestDockerScriptVerification(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	s := b.shopSpec()
	s.Script, s.Back = "partial.sh", "restore.sh"
	b.sh(`cd /opt/shop
cat > partial.sh <<'X'
set -eu
export SHOP_TAG=$1
docker compose up -d --no-deps api
X
echo 'SHOP_TAG=1.0 docker compose up -d' > restore.sh
chown shopper: *.sh
usermod -aG docker shopper`)
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, "Version 1.0 runs again")
	b.shopIs("1.0")
	var info wire.DockerInfo
	b.must(wire.OpDockerInfo, s.DockerRef, &info)
	if info.Version != "1.0" || len(info.History) != 1 || !info.History[0].Seen {
		t.Fatalf("partial release recorded as a success: %+v", info.History)
	}

	b.sh(`cd /opt/shop && echo 'SHOP_TAG=$1 docker compose up -d' > partial.sh`)
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "answers 503")
	b.shopIs("1.0")
	b.sh(`cd /opt/shop && echo 'SHOP_TAG=$1 docker compose up -d && docker stop shop-worker-1' > partial.sh`)
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, "worker")
	b.shopIs("1.0")
	b.sh("docker inspect -f '{{.State.Status}}' shop-worker-1 | grep -qx running")
}

// A service somebody stopped must not keep a failed deploy from going back.
func TestDockerStoppedService(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	s := b.shopSpec()
	b.sh("docker stop -t 1 shop-worker-1")
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "Version 1.0 runs again")
	b.shopIs("1.0")
	if got := b.sh("docker inspect -f '{{.State.Status}} {{.Config.Image}}' shop-worker-1"); got != "running 127.0.0.1:5000/shop/shop-api:1.0" {
		t.Fatal("the worker: " + got)
	}
}

// Many apps have a service that prepares something and exits, without another
// one that waits for it.
func TestDockerRunsOnce(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	b.sh(`cd /opt/shop && sed -i 's|^volumes:$|  setup:\n    image: ${SHOP_REGISTRY}/shop-api:${SHOP_TAG}\n    entrypoint: ["sh", "-c", "exit $${SETUP_CODE:-0}"]\n    env_file: .env\n  seed:\n    image: pgvector/pgvector:pg16\n    entrypoint: ["true"]\nvolumes:|' compose.yml`)
	s := b.shopSpec()
	db := b.sh("docker inspect -f '{{.Id}} {{.State.StartedAt}}' shop-postgres-1")
	for _, v := range []string{"1.1", "1.2"} { // new to the app, and then there already
		b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: v}, nil)
		b.shopIs(v)
	}
	if b.sh("docker inspect -f '{{.Id}} {{.State.StartedAt}}' shop-postgres-1") != db {
		t.Fatal("the database was restarted")
	}
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "2.0-broken"}, "Version 1.2 runs again")
	b.shopIs("1.2")
	b.sh("echo SETUP_CODE=3 >> /opt/shop/.env")
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, "setup is exited (exit code 3)")
}

// After a recovery that failed, the agent tries again when it next starts. By
// then somebody may have put another version live.
func TestDockerLateRecovery(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	s := b.shopSpec()
	mark := filepath.Join(b.a.dockerState("shop"), "deploying")
	tag := func(v string) []wire.EnvVar { return merge(s.Vars, map[string]string{"SHOP_TAG": v}) }
	for _, tc := range []struct{ cut, runs, want string }{
		{"2.0-broken", "1.1", "1.1"}, // another version by hand
		{"1.2", "1.2", "1.2"},        // the same one, finished by hand
		{"2.0-broken", "2.0-broken", "1.0"},
		{"1.2", "1.0", "1.0"}, // cut off before a container changed
	} {
		b.sh("sed -i /SHOP_TAG/d /opt/shop/.env; echo SHOP_TAG=" + tc.cut + " >> /opt/shop/.env; cd /opt/shop && SHOP_REGISTRY=127.0.0.1:5000/shop SHOP_TAG=" + tc.runs + " docker compose up -d")
		data, _ := json.Marshal(dockerMark{Spec: s, Old: tag("1.0"), New: tag(tc.cut)})
		if err := errors.Join(os.MkdirAll(filepath.Dir(mark), 0o700), os.WriteFile(mark, data, 0o600)); err != nil {
			t.Fatal(err)
		}
		b.a.recoverDocker(context.Background())
		b.shopIs(tc.want)
		b.sh("grep -qx SHOP_TAG=" + tc.want + " /opt/shop/.env")
		if exists(mark) {
			t.Fatalf("%+v: the mark is still there", tc)
		}
	}
	// A deploy that works also ends an earlier one that was cut off.
	if err := os.WriteFile(mark, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.must(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, nil)
	if exists(mark) {
		t.Fatal("the mark outlived a good deploy")
	}
}

// A failed immediate rollback still needs the old release on the next start.
func TestDockerRetryFailedRollback(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	s := b.shopSpec()
	b.sh(`cd /opt/shop && echo SETUP_CODE=3 >> .env && sed -i 's|^volumes:$|  setup:\n    image: ${SHOP_REGISTRY}/shop-api:${SHOP_TAG}\n    entrypoint: ["sh", "-c", "exit $${SETUP_CODE:-0}"]\n    env_file: .env\nvolumes:|' compose.yml`)
	b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, "Going back didn't work either")
	mark := filepath.Join(b.a.dockerState(s.Project), "deploying")
	if !exists(mark) {
		t.Fatal("the failed rollback lost its recovery record")
	}
	b.sh("sed -i /SETUP_CODE/d /opt/shop/.env")
	b.a.recoverDocker(context.Background())
	b.shopIs("1.0")
	b.sh("docker inspect -f '{{.State.Status}} {{.State.ExitCode}}' shop-setup-1 | grep -qx 'exited 0'")
	if exists(mark) {
		t.Fatal("successful retry left a recovery record")
	}
}

// The record of a failed way back must not undo what somebody did since.
func TestDockerForgetsRecovery(t *testing.T) {
	b := newDockerBox(t)
	var s wire.DockerSpec
	var mark string
	const hand = "sed -i /SETUP_CODE/d /opt/shop/.env; cd /opt/shop && SHOP_REGISTRY=127.0.0.1:5000/shop SHOP_TAG=1.1 docker compose "
	fail := func() {
		t.Helper()
		b.freshShop("1.0")
		s = b.shopSpec()
		mark = b.a.markFile(s.Project)
		b.sh(`cd /opt/shop && echo SETUP_CODE=3 >> .env && sed -i 's|^volumes:$|  setup:\n    image: ${SHOP_REGISTRY}/shop-api:${SHOP_TAG}\n    entrypoint: ["sh", "-c", "exit $${SETUP_CODE:-0}"]\n    env_file: .env\nvolumes:|' compose.yml`)
		b.refused(wire.OpDockerDeploy, wire.DockerDeploy{Spec: s, Version: "1.1"}, "Going back didn't work either")
		if !exists(mark) {
			t.Fatal("no recovery record")
		}
	}
	const up = "docker ps -q --filter label=com.docker.compose.project=shop | wc -l"

	// Repaired in the panel.
	fail()
	var e wire.DockerEnv
	b.must(wire.OpDockerEnv, s.DockerRef, &e)
	b.must(wire.OpDockerEnvSave, wire.DockerEnvSave{Spec: s, IfSum: e.Sum, Apply: true, Unset: []string{"SETUP_CODE"}}, nil)
	if exists(mark) {
		t.Fatal("the record outlived the repair")
	}

	// Stopped in the panel without a repair.
	fail()
	b.must(wire.OpDockerAction, wire.DockerAction{DockerRef: s.DockerRef, Action: "stop"}, nil)
	b.a.recoverDocker(context.Background())
	if n := b.sh(up); n != "0" {
		t.Fatal("a stopped app was started")
	}

	// Stopped by hand.
	fail()
	b.sh(hand + "stop -t 1")
	b.a.recoverDocker(context.Background())
	if n := b.sh(up); n != "0" {
		t.Fatal("an app stopped by hand was started")
	}

	// The version that failed put live by hand, and a worker down later.
	fail()
	b.sh(hand + "up -d")
	b.shopIs("1.1")
	b.sh("docker stop -t 1 shop-worker-1")
	b.a.recoverDocker(context.Background())
	b.shopIs("1.1")
	b.sh("docker start shop-worker-1")
	b.a.recoverDocker(context.Background())
	b.shopIs("1.1")
	if exists(mark) {
		t.Fatal("a healthy release left a record")
	}
}

// One newer API container does not prove that the whole app was replaced.
func TestDockerPartialManualRecovery(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	s := b.shopSpec()
	mark := filepath.Join(b.a.dockerState(s.Project), "deploying")
	tag := func(v string) []wire.EnvVar { return merge(s.Vars, map[string]string{"SHOP_TAG": v}) }
	data, err := json.Marshal(dockerMark{Spec: s, Old: tag("1.0"), New: tag("2.0-broken")})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(mark), 0o700), os.WriteFile(mark, data, 0o600)); err != nil {
		t.Fatal(err)
	}
	const update = "cd /opt/shop && SHOP_REGISTRY=127.0.0.1:5000/shop SHOP_TAG=1.1 docker compose up -d --no-deps "
	b.sh("echo SHOP_TAG=2.0-broken >> /opt/shop/.env")
	b.sh(update + "api")
	b.a.recoverDocker(context.Background())
	b.shopIs("1.1")
	b.sh("docker inspect -f '{{.Config.Image}}' shop-worker-1 | grep -q ':1.0$'")
	b.sh("grep -qx SHOP_TAG=2.0-broken /opt/shop/.env")
	if !exists(mark) {
		t.Fatal("a mixed API and worker release cleared the recovery record")
	}
	b.sh(update + "worker")
	b.a.recoverDocker(context.Background())
	b.sh("grep -qx SHOP_TAG=1.1 /opt/shop/.env")
	if exists(mark) {
		t.Fatal("a completed manual release still needs recovery")
	}
}

func TestDockerImages(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.0")
	b.sh(`docker pull -q 127.0.0.1:5000/shop/shop-api:1.1; docker pull -q 127.0.0.1:5000/shop/shop-migrate:1.1
for v in 1 2 3 4; do printf 'FROM scratch\nLABEL v=%s\n' $v | docker build -q -t odd:$v - ; sleep 1; done
printf 'FROM registry:2\nRUN head -c 30000000 /dev/urandom > /big\n' | docker build -q -t big:1 -
docker rm -f odd stopped 2>/dev/null; docker create --name odd odd:4 x; docker create --name stopped registry:2`)
	list := func() (gone []string, all map[string]wire.DockerImage, ids []string) {
		var l wire.DockerImages
		b.must(wire.OpDockerImages, struct{}{}, &l)
		all = map[string]wire.DockerImage{}
		for _, x := range l.Images {
			for _, n := range x.Names {
				all[n] = x
				if x.Keep == "" {
					gone = append(gone, n)
				}
			}
			ids = append(ids, x.ID)
		}
		return
	}
	gone, all, ids := list()
	for _, n := range []string{"odd:1", "big:1"} {
		if !slices.Contains(gone, n) || !all[n].Local && b.sh("docker info -f '{{.DriverStatus}}' | grep -c containerd || true") == "0" {
			t.Fatalf("%s: %+v", n, all[n])
		}
	}
	for _, n := range []string{"odd:2", "odd:3", "odd:4", "registry:2", "127.0.0.1:5000/shop/shop-api:1.0"} {
		if slices.Contains(gone, n) || all[n].ID == "" {
			t.Fatalf("%s would go: %+v", n, all[n])
		}
	}
	// Every ID is asked for, but only what has no reason to stay goes.
	var r wire.DockerCleaned
	b.must(wire.OpDockerClean, wire.DockerClean{IDs: ids, Cache: true}, &r)
	if r.Images < 2 || r.Freed < 25_000_000 {
		t.Fatalf("%+v", r)
	}
	left, now, _ := list()
	if len(left) > 0 || now["odd:1"].ID != "" || now["odd:2"].ID == "" || now["registry:2"].ID == "" {
		t.Fatalf("%v %+v", left, now)
	}
	b.shopIs("1.0")
	b.sh("docker start stopped >/dev/null && docker rm -f stopped odd")
}
