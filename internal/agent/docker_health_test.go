package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func releaseContainer(name, tag string) inspected {
	var c inspected
	c.ID = "container-for-" + name
	c.Config.Labels = map[string]string{serviceKey: name}
	c.Config.Image = "local/" + name + ":" + tag
	c.State.Status = "running"
	return c
}

func TestRunningAgreesAcrossServices(t *testing.T) {
	var model composeFile
	if err := json.Unmarshal([]byte(`{"services":{"api":{"image":"${REGISTRY}/api:${TAG}"},"worker":{"image":"${REGISTRY}/worker:${TAG}"}}}`), &model); err != nil {
		t.Fatal(err)
	}
	api, worker := releaseContainer("api", "new"), releaseContainer("worker", "old")
	for _, set := range [][]inspected{{api, worker}, {worker, api}, {api, worker, api}} {
		vars, tag := running(&model, set)
		if tag != "TAG" || vars[tag] != "" || vars["REGISTRY"] != "local" {
			t.Errorf("mixed releases have no single version, got %v (%s)", vars, tag)
		}
	}
	worker.Config.Image = "local/worker:new"
	if vars, tag := running(&model, []inspected{api, worker}); vars[tag] != "new" {
		t.Fatalf("coherent version missing: %v", vars)
	}
}

type releaseEngine []inspected

func (e releaseEngine) RoundTrip(r *http.Request) (*http.Response, error) {
	var list []container
	var data any
	for _, c := range e {
		list = append(list, container{ID: c.ID, Names: []string{"/" + c.ID}, Labels: c.Config.Labels})
		if r.URL.Path == "/containers/"+c.ID+"/json" {
			data = c
		}
	}
	if r.URL.Path == "/containers/json" {
		data = list
	}
	if data == nil {
		return nil, os.ErrNotExist
	}
	body, err := json.Marshal(data)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, err
}

// A successful script and a responsive API alone must never certify a release.
func TestDockerReleaseVerification(t *testing.T) {
	dir := t.TempDir()
	s := wire.DockerSpec{DockerRef: wire.DockerRef{Project: "shop", Dir: dir, Files: []string{filepath.Join(dir, "compose.yml")}}, VersionVar: "TAG", HealthSecs: 1, Script: "deploy.sh"}
	// Compose returns only active services when it resolves the project.
	for name, text := range map[string]string{
		"docker": `#!/bin/sh
case " $* " in
*" --no-interpolate "*) echo '{"services":{"api":{"image":"local/api:${TAG}"},"worker":{"image":"local/worker:${TAG}"}}}' ;;
*" config "*) echo '{"services":{"api":{"image":"local/api:new"},"worker":{"image":"local/worker:new"}}}' ;;
esac
`,
		"runuser": "#!/bin/sh\nexit 0\n", "deploy.sh": "", "compose.yml": "",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	old := dockerClient
	t.Cleanup(func() { dockerClient = old })
	emit := func(any) error { return nil }
	api := releaseContainer("api", "new")
	for _, tc := range []struct {
		name, status, version string
		missing               bool
		code                  int
		want                  string
	}{
		{"script declares success with HTTP 503", "running", "new", false, 503, "503"},
		{"redirect is not readiness", "running", "new", false, 302, "302"},
		{"worker stopped normally", "exited", "new", false, 200, "worker"},
		{"worker never started", "created", "new", false, 200, "worker"},
		{"worker restarting", "restarting", "new", false, 200, "worker"},
		{"worker missing", "", "", true, 200, "worker"},
		{"worker on old image", "running", "old", false, 200, "worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code) }))
			defer server.Close()
			s.Health = server.URL
			engine := releaseEngine{api}
			if !tc.missing {
				worker := releaseContainer("worker", tc.version)
				worker.State.Status = tc.status
				engine = append(engine, worker)
			}
			dockerClient = &http.Client{Transport: engine}
			err := New("test").dockerScript(context.Background(), s, &wire.DockerRelease{Version: "new"}, []wire.EnvVar{{Key: "TAG", Value: "old"}}, []inspected{releaseContainer("api", "old"), releaseContainer("worker", "old")}, emit)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("expected failure mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCheckContainers(t *testing.T) {
	api := releaseContainer("api", "1.1")
	worker := releaseContainer("worker", "1.1")
	extra := worker
	extra.ID = "second"
	worker.Image, extra.Image = "id:worker", "id:worker"
	job := releaseContainer("init", "1.1")
	job.State.Status = "exited"
	plan := map[string]expectedService{
		"api":       {image: api.Config.Image, count: 1},
		"worker":    {image: worker.Config.Image, count: 2},
		"init":      {image: job.Config.Image, count: 1, job: true},
		"migration": {job: true},
	}
	healthy := []inspected{api, worker, extra, job}
	if got, _, err := checkContainers(plan, healthy); err != nil || len(got) != 3 {
		t.Fatalf("valid plan: %v, %v", got, err)
	}
	for _, tc := range []struct {
		name   string
		change func([]inspected) []inspected
	}{
		{"missing replica", func(in []inspected) []inspected { return append(in[:2], in[3]) }},
		{"missing init", func(in []inspected) []inspected { return in[:3] }},
		{"failed init", func(in []inspected) []inspected { in[3].State.ExitCode = 1; return in }},
		{"unfinished init", func(in []inspected) []inspected { in[3].State.Status = "running"; return in }},
		{"same tag different build", func(in []inspected) []inspected { in[2].Image = "id:old"; return in }},
		{"stale replica", func(in []inspected) []inspected { in[2].Config.Image = "local/worker:old"; return in }},
		{"unhealthy", func(in []inspected) []inspected {
			in[0].State.Health = &struct{ Status string }{"unhealthy"}
			return in
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := checkContainers(plan, tc.change(append([]inspected(nil), healthy...))); err == nil {
				t.Fatal("accepted incomplete release")
			}
		})
	}
	// Without a service that waits for it, a one-off may still finish.
	once := map[string]expectedService{"api": plan["api"], "init": {count: 1, once: true}}
	if got, _, err := checkContainers(once, []inspected{api, job}); err != nil || len(got) != 1 {
		t.Fatalf("a one-off that finished: %v, %v", got, err)
	}
	job.State.ExitCode = 1
	if _, _, err := checkContainers(once, []inspected{api, job}); err == nil {
		t.Fatal("a one-off that failed was accepted")
	}
	plan["api"] = expectedService{count: 1, health: true}
	if _, _, err := checkContainers(plan, healthy); err == nil {
		t.Fatal("missing health result was accepted")
	}
}

func TestDeploymentServices(t *testing.T) {
	dir := t.TempDir()
	s := wire.DockerSpec{DockerRef: wire.DockerRef{Project: "shop", Dir: dir, Files: []string{filepath.Join(dir, "compose.yml")}}, VersionVar: "TAG", Migrate: "migrate"}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
case " $* " in
*" --no-interpolate "*) echo '{"services":{"api":{"image":"shop:${TAG}"},"admin":{"image":"admin:${ADMIN_TAG}"}}}' ;;
*) echo '{"services":{"api":{"image":"shop:1.1","depends_on":{"setup":{"condition":"service_completed_successfully"}},"healthcheck":{"test":["CMD","true"]}},"setup":{"image":"init"},"disabled":{"scale":0},"migrate":{},"worker":{"deploy":{"replicas":2}}}}' ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	plan, err := deploymentServices(context.Background(), s, []wire.EnvVar{{Key: "TAG", Value: "1.1"}})
	if err != nil || len(plan) != 4 || plan["worker"].count != 2 || !plan["api"].health || !plan["setup"].job || !plan["migrate"].job || plan["migrate"].count != 0 {
		t.Fatalf("wrong service plan: %+v %v", plan, err)
	}
	if plan["api"].once || plan["setup"].once || !plan["worker"].once {
		t.Fatalf("only a service without a health check or restart policy may finish: %+v", plan)
	}
	s.Migrate = "setup"
	required, err := deploymentServices(context.Background(), s, []wire.EnvVar{{Key: "TAG", Value: "1.1"}})
	if err != nil || required["setup"].count != 1 {
		t.Errorf("a required init service must finish, even when it is the migration job: %v %v", required, err)
	}
	for _, k := range []string{"ADMIN_TAG", "UNUSED"} {
		s.VersionVar = k
		if _, err = deploymentServices(context.Background(), s, []wire.EnvVar{{Key: k, Value: "1.2"}}); err == nil {
			t.Errorf("release using only %s was accepted", k)
		}
	}
}

func TestReleaseTargetsProtectPartialStack(t *testing.T) {
	dir := t.TempDir()
	s := wire.DockerSpec{DockerRef: wire.DockerRef{Project: "shop", Dir: dir, Files: []string{filepath.Join(dir, "compose.yml")}}, VersionVar: "TAG"}
	script := `#!/bin/sh
case " $* " in
*" --no-interpolate "*) echo '{"services":{"api":{"image":"local/api:${TAG}"}}}' ;;
*" config "*) echo '{"services":{"api":{"image":"local/api:new"},"db":{"image":"local/db:16"},"cache":{"image":"local/cache:1"}}}' ;;
*" image inspect "*) echo 'sha256:current' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	db := releaseContainer("db", "16")
	vars := []wire.EnvVar{{Key: "TAG", Value: "new"}}
	db.Image = "sha256:current"
	if _, _, err := releaseTargets(context.Background(), s, vars, []inspected{db}); err != nil {
		t.Fatal(err)
	}
	db.Image = "sha256:old"
	if _, _, err := releaseTargets(context.Background(), s, vars, []inspected{db}); err == nil || !strings.Contains(err.Error(), "db") {
		t.Fatalf("missing cache would allow Compose to replace the database: %v", err)
	}
}

func TestRecoveryKeepsRunningDatabase(t *testing.T) {
	dir := t.TempDir()
	s := wire.DockerSpec{DockerRef: wire.DockerRef{Project: "shop", Dir: dir, Files: []string{filepath.Join(dir, "compose.yml")}}, VersionVar: "TAG", HealthSecs: 10}
	// After an agent restart there is no in-memory copy of the old containers.
	// A full up would replace the database because its local tag has moved.
	script := `#!/bin/sh
case " $* " in
*" --no-interpolate "*) echo '{"services":{"api":{"image":"local/api:${TAG}"},"db":{"image":"local/db:16"}}}' ;;
*" config "*) echo '{"services":{"api":{"image":"local/api:old"},"db":{"image":"local/db:16"}}}' ;;
*" up "*) case " $* " in
  *" db "*) echo "would replace the database"; exit 1 ;;
  *" --no-deps api "*) exit 0 ;;
  *) echo "would update dependencies"; exit 1 ;;
esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	prior := dockerClient
	t.Cleanup(func() { dockerClient = prior })
	dockerClient = &http.Client{Transport: releaseEngine{releaseContainer("api", "old"), releaseContainer("db", "16")}}
	vars := []wire.EnvVar{{Key: "TAG", Value: "old"}}
	a := New("test")
	a.StateDir = t.TempDir()
	if err := os.WriteFile(s.Files[0], nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.dockerState(s.Project), 0700); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(a.dockerState(s.Project), "deploying")
	data, _ := json.Marshal(dockerMark{Spec: s, Old: vars})
	if err := os.WriteFile(mark, data, 0600); err != nil {
		t.Fatal(err)
	}
	// Docker may still be coming up when the agent first starts.
	ready := dockerClient
	dockerClient = &http.Client{Transport: unavailableEngine{}}
	a.recoverDocker(context.Background())
	if !exists(mark) {
		t.Fatal("lost recovery information before Docker became available")
	}
	dockerClient = ready
	a.recoverDocker(context.Background())
	if exists(mark) {
		t.Fatal("recovery did not finish")
	}
}

type unavailableEngine struct{}

func (unavailableEngine) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, os.ErrNotExist
}

func TestDockerActiveRelease(t *testing.T) {
	dir := t.TempDir()
	s := wire.DockerSpec{DockerRef: wire.DockerRef{Project: "shop", Dir: dir, Files: []string{filepath.Join(dir, "compose.yml")}}, VersionVar: "TAG", Vars: []wire.EnvVar{{Key: "REGISTRY", Value: "new"}}, HealthSecs: 8, Script: "deploy.sh", Back: "back.sh"}
	for name, body := range map[string]string{
		"docker": `#!/bin/sh
case " $* " in
*" --no-interpolate "*) echo '{"services":{"api":{"image":"${REGISTRY}/api:${TAG}"},"worker":{"image":"${REGISTRY}/worker:${TAG}"},"admin":{"image":"${REGISTRY}/admin:${TAG}","profiles":["admin"]}}}' ;;
*) printf '{"services":{"api":{"image":"%s/api:%s"},"worker":{"image":"%s/worker:%s"}}}\n' "$REGISTRY" "$TAG" "$REGISTRY" "$TAG" ;;
esac
`,
		"compose.yml": "", "back.sh": "", "runuser": "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	prior := dockerClient
	t.Cleanup(func() { dockerClient = prior })
	api, worker, admin := releaseContainer("api", "1.0"), releaseContainer("worker", "1.0"), releaseContainer("admin", "0.9")
	admin.State.Status = "exited"
	dockerClient = &http.Client{Transport: releaseEngine{api, worker, admin}}
	f, err := readCompose(context.Background(), s.DockerRef)
	if err != nil {
		t.Fatal(err)
	}
	_, _, missing, err := activeRelease(context.Background(), s, f, []inspected{api})
	if err != nil || len(missing) != 1 || missing[0] != "worker" {
		t.Fatalf("a missing worker should be reported, an inactive admin should not: %v %v", missing, err)
	}
	got, _, err := nowRunning(context.Background(), s)
	if err != nil || value(got, "TAG") != "1.0" {
		t.Errorf("inactive admin changed the live version: %v %v", got, err)
	}
	dockerClient = &http.Client{Transport: releaseEngine{api, worker}}
	before := merge(s.Vars, map[string]string{"TAG": "1.0"})
	rel := wire.DockerRelease{Vars: s.Vars}
	if err := New("test").dockerScript(context.Background(), s, &rel, before, nil, func(any) error { return nil }); err != nil || rel.Version != "1.0" || value(rel.Vars, "REGISTRY") != "local" {
		t.Errorf("same tag from the old registry must count as a rollback: %v %v", rel, err)
	}
}
