package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Docker apps are left where they are. The agent asks the server's own Docker
// about them only when someone looks, and runs nothing next to it. Reading goes
// through Docker's socket; changes go through docker compose, the way a person
// would make them.

const (
	dockerSock  = "/var/run/docker.sock"
	dockerDir   = "/srv/iwos/docker" // apps made in the panel
	projectKey  = "com.docker.compose.project"
	serviceKey  = "com.docker.compose.service"
	dockerSaves = 20
)

var dockerClient = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", dockerSock)
	},
	IdleConnTimeout: 5 * time.Second,
}}

func dockerAPI(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	res, err := dockerClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Docker isn't running on this server")
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		var e struct{ Message string }
		_ = json.NewDecoder(res.Body).Decode(&e)
		return errors.New("Docker: " + first(e.Message, res.Status))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

type dockerMount struct{ Type, Name, Source, Destination string }

// container is what Docker's list says about one.
type container struct {
	ID     string `json:"Id"`
	Names  []string
	Image  string
	State  string
	Status string
	Labels map[string]string
	Ports  []struct{ PublicPort int }
	Mounts []dockerMount
}

func (c container) name() string {
	if len(c.Names) == 0 {
		return c.ID[:12]
	}
	return strings.TrimPrefix(c.Names[0], "/")
}
func (c container) service() string { return c.Labels[serviceKey] }
func (c container) health() string {
	for _, h := range []string{"unhealthy", "healthy", "health: starting"} {
		if strings.Contains(c.Status, "("+h+")") {
			return strings.TrimPrefix(h, "health: ")
		}
	}
	return ""
}

func (c container) wire() wire.DockerContainer {
	d := wire.DockerContainer{ID: c.ID[:12], Name: c.name(), Service: c.service(), Image: c.Image, State: c.State, Health: c.health(), Status: c.Status, Ports: []int{}}
	for _, p := range c.Ports {
		if p.PublicPort > 0 && !slices.Contains(d.Ports, p.PublicPort) {
			d.Ports = append(d.Ports, p.PublicPort)
		}
	}
	slices.Sort(d.Ports)
	return d
}

// containers lists them all, or one project's, without the short-lived ones of
// docker compose run.
func containers(ctx context.Context, project string) ([]container, error) {
	q := "/containers/json?all=1"
	if project != "" {
		f, _ := json.Marshal(map[string][]string{"label": {projectKey + "=" + project}})
		q += "&filters=" + url.QueryEscape(string(f))
	}
	var l []container
	if err := dockerAPI(ctx, "GET", q, &l); err != nil {
		return nil, err
	}
	l = slices.DeleteFunc(l, func(c container) bool { return strings.EqualFold(c.Labels["com.docker.compose.oneoff"], "true") })
	slices.SortFunc(l, func(a, b container) int { return strings.Compare(a.name(), b.name()) })
	return l, nil
}

func measureContainers(ctx context.Context, l []wire.DockerContainer) {
	var wg sync.WaitGroup
	for i := range l {
		if l[i].State != "running" {
			continue
		}
		wg.Go(func() {
			var s struct {
				Memory struct {
					Usage uint64            `json:"usage"`
					Stats map[string]uint64 `json:"stats"`
				} `json:"memory_stats"`
			}
			if dockerAPI(ctx, "GET", "/containers/"+l[i].ID+"/stats?stream=false&one-shot=true", &s) == nil {
				l[i].Memory = s.Memory.Usage - min(s.Memory.Usage, s.Memory.Stats["inactive_file"]) // the way docker stats counts
			}
		})
	}
	wg.Wait()
}

func refOf(c container) wire.DockerRef {
	r := wire.DockerRef{Project: c.Labels[projectKey], Dir: c.Labels[projectKey+".working_dir"]}
	if f := c.Labels[projectKey+".config_files"]; f != "" {
		r.Files = strings.Split(f, ",")
	}
	if r.Validate() != nil {
		return wire.DockerRef{Project: r.Project}
	}
	return r
}

func (a *Agent) dockerList(ctx context.Context) (*wire.DockerList, error) {
	out := &wire.DockerList{Apps: []wire.DockerApp{}, Others: []wire.DockerContainer{}}
	if !exists(dockerSock) {
		return out, nil
	}
	var v struct{ Version string }
	if dockerAPI(ctx, "GET", "/version", &v) != nil {
		return out, nil
	}
	out.Docker, out.Compose = v.Version, hasCompose(ctx)
	l, err := containers(ctx, "")
	if err != nil {
		return nil, err
	}
	all := make([]wire.DockerContainer, len(l))
	for i, c := range l {
		all[i] = c.wire()
	}
	measureContainers(ctx, all)
	for i, c := range l {
		p := c.Labels[projectKey]
		if !wire.ValidProject(p) {
			out.Others = append(out.Others, all[i])
			continue
		}
		at := slices.IndexFunc(out.Apps, func(x wire.DockerApp) bool { return x.Project == p })
		if at < 0 {
			at = len(out.Apps)
			out.Apps = append(out.Apps, wire.DockerApp{DockerRef: refOf(c)})
		}
		out.Apps[at].Containers = append(out.Apps[at].Containers, all[i])
	}
	slices.SortFunc(out.Apps, func(a, b wire.DockerApp) int { return strings.Compare(a.Project, b.Project) })
	return out, nil
}

func hasCompose(ctx context.Context) bool {
	_, err := run(ctx, "docker", "compose", "version", "--short")
	return err == nil
}

// locate fills in a reference that only has a name.
func locate(ctx context.Context, r wire.DockerRef) (wire.DockerRef, error) {
	if err := r.Validate(); err != nil {
		return r, err
	}
	if !r.Known() {
		l, err := containers(ctx, r.Project)
		if err != nil {
			return r, err
		}
		if len(l) == 0 {
			return r, fmt.Errorf("%s has no containers on this server any more", r.Project)
		}
		if r = refOf(l[0]); !r.Known() {
			return r, fmt.Errorf("%s doesn't say where its compose file is", r.Project)
		}
	}
	for _, f := range r.Files {
		if !exists(f) {
			return r, fmt.Errorf("its compose file %s isn't there any more", f)
		}
	}
	return r, nil
}

// ownerOf is who a file belongs to. Compose and scripts run with that person's
// Docker login, because that is the one a deploy from elsewhere uses.
func ownerOf(file string) (uid, gid int, name, home string) {
	in, err := os.Stat(file)
	if err != nil {
		return 0, 0, "root", "/root"
	}
	st := in.Sys().(*syscall.Stat_t)
	uid, gid, name, home = int(st.Uid), int(st.Gid), "root", "/root"
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		name, home = u.Username, u.HomeDir
	}
	return
}

// compose is docker compose on one app. Vars go before what .env says.
func compose(ctx context.Context, r wire.DockerRef, vars []wire.EnvVar, args ...string) *exec.Cmd {
	base := []string{"compose", "--ansi", "never", "--progress", "plain", "-p", r.Project, "--project-directory", r.Dir}
	for _, f := range r.Files {
		base = append(base, "-f", f)
	}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "HOME=/root")
	if _, _, _, home := ownerOf(r.Files[0]); !exists("/root/.docker/config.json") && exists(home+"/.docker/config.json") {
		cmd.Env = append(cmd.Env, "DOCKER_CONFIG="+home+"/.docker")
	}
	for _, v := range vars {
		cmd.Env = append(cmd.Env, v.Key+"="+v.Value)
	}
	return cmd
}

// said runs a command for its lines, and puts the last one in the error.
func said(ctx context.Context, line func(string), cmd *exec.Cmd) error {
	last := ""
	err := streamCmd(ctx, func(l string) {
		if l = strings.TrimSpace(l); l != "" {
			last = l
			line(l)
		}
	}, cmd)
	if err != nil && ctx.Err() == nil && last != "" {
		return errors.New(last)
	}
	return err
}

type composeFile struct {
	Services map[string]struct {
		Image    string          `json:"image"`
		Profiles []string        `json:"profiles"`
		Build    json.RawMessage `json:"build"`
	} `json:"services"`
}

// readCompose lets Compose read its file, with variables left as they are.
func readCompose(ctx context.Context, r wire.DockerRef) (*composeFile, error) {
	cmd := compose(ctx, r, nil, "--profile", "*", "config", "--no-interpolate", "--format", "json")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		return nil, errors.New(first(msg, err.Error()))
	}
	f := &composeFile{}
	return f, json.Unmarshal(out.Bytes(), f)
}

var composeVar = regexp.MustCompile(`\$(?:\{([A-Za-z_][A-Za-z0-9_]*)(?::?[-?+][^}]*)?\}|([A-Za-z_][A-Za-z0-9_]*))`)

// matchImage reads the variables of an image name such as ${REGISTRY}/api:${TAG}
// back from the name a running container has. tag is the one that holds the
// whole version.
func matchImage(tmpl, image string) (vars map[string]string, tag string) {
	at := composeVar.FindAllStringSubmatchIndex(tmpl, -1)
	if at == nil {
		return nil, ""
	}
	re, last, names := "^", 0, []string{}
	for _, m := range at {
		re += regexp.QuoteMeta(tmpl[last:m[0]])
		last = m[1]
		s := m[2:4]
		if s[0] < 0 {
			s = m[4:6]
		}
		names = append(names, tmpl[s[0]:s[1]])
		if m[0] > 0 && tmpl[m[0]-1] == ':' && m[1] == len(tmpl) {
			tag = names[len(names)-1]
			re += "([^:/@]+)"
		} else {
			re += "(.+)"
		}
	}
	m := regexp.MustCompile(re + regexp.QuoteMeta(tmpl[last:]) + "$").FindStringSubmatch(image)
	if m == nil {
		return nil, tag
	}
	vars = map[string]string{}
	for i, n := range names {
		vars[n] = m[i+1]
	}
	return vars, tag
}

// inspected is what the list of containers doesn't tell.
type inspected struct {
	ID     string `json:"Id"`
	Image  string // ID of the image it runs
	Config struct {
		Image  string
		Env    []string
		Labels map[string]string
	}
	RestartCount int
	State        struct {
		Status    string
		Pid       int
		StartedAt string
		ExitCode  int
		Health    *struct{ Status string }
	}
}

func (c inspected) env(key string) string {
	for _, e := range c.Config.Env {
		if v, ok := strings.CutPrefix(e, key+"="); ok {
			return v
		}
	}
	return ""
}

func inspect(ctx context.Context, l []container) ([]inspected, error) {
	out := make([]inspected, len(l))
	for i, c := range l {
		if err := dockerAPI(ctx, "GET", "/containers/"+c.ID+"/json", &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Compose keeps disabled profiles in the uninterpolated model. Use observed
// variables to resolve which services are enabled before comparing versions.
func activeRelease(ctx context.Context, s wire.DockerSpec, f *composeFile, in []inspected) (map[string]string, string, []string, error) {
	var missing []string
	if len(in) > 0 {
		hints := map[string]string{}
		count := map[string]int{}
		for _, c := range in {
			count[c.Config.Labels[serviceKey]]++
			got, _ := matchImage(f.Services[c.Config.Labels[serviceKey]].Image, c.Config.Image)
			for key, v := range got {
				hints[key] = v
			}
		}
		plan, err := resolveServices(ctx, s, merge(s.Vars, hints))
		if err != nil {
			return nil, "", nil, err
		}
		// An empty list means every active replica is accounted for.
		// A nil list means the service plan has not been checked.
		missing = []string{}
		for name, svc := range plan {
			if !svc.job && count[name] < svc.count {
				missing = append(missing, name)
			}
		}
		slices.Sort(missing)
		active := &composeFile{Services: maps.Clone(f.Services)}
		for name := range active.Services {
			if svc, ok := plan[name]; !ok || svc.job {
				delete(active.Services, name)
			}
		}
		f = active
	}
	vars, tag := running(f, in)
	return vars, tag, missing, nil
}

// running works out the version and the other variables that the containers
// were started with. A blank value records a disagreement between replicas.
func running(f *composeFile, in []inspected) (vars map[string]string, tag string) {
	vars = map[string]string{}
	count := map[string]int{}
	for _, s := range f.Services {
		if _, t := matchImage(s.Image, ""); t != "" {
			count[t]++
		}
	}
	for t, n := range count { // the one most services use is the app's own version
		if tag == "" || n > count[tag] || n == count[tag] && t < tag {
			tag = t
		}
	}
	for _, c := range in {
		tmpl := f.Services[c.Config.Labels[serviceKey]].Image
		got, _ := matchImage(tmpl, c.Config.Image)
		for _, m := range composeVar.FindAllStringSubmatch(tmpl, -1) {
			k := first(m[1], m[2])
			v := got[k]
			if old, ok := vars[k]; ok && old != v {
				v = ""
			}
			vars[k] = v
		}
	}
	return
}

func dbEngine(c container) string {
	for _, m := range c.Mounts {
		switch {
		case strings.HasPrefix(m.Destination, "/var/lib/postgresql"):
			return "pg"
		case m.Destination == "/var/lib/mysql":
			return "mysql"
		}
	}
	return ""
}

func (a *Agent) dockerInfo(ctx context.Context, r wire.DockerRef) (*wire.DockerInfo, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	l, err := containers(ctx, r.Project)
	if err != nil {
		return nil, err
	}
	out := &wire.DockerInfo{DockerApp: wire.DockerApp{DockerRef: r, Containers: []wire.DockerContainer{}}, Services: []wire.DockerService{}, Scripts: []string{},
		Databases: []string{}, Volumes: []string{}, Outside: []string{}, History: a.dockerHistory(r.Project), EnvSaves: a.envSaves(r.Project)}
	for _, c := range l {
		out.Containers = append(out.Containers, c.wire())
	}
	measureContainers(ctx, out.Containers)
	slices.Reverse(out.History)
	if r, err = locate(ctx, r); err != nil {
		if len(l) == 0 {
			return nil, err
		}
		out.Problem = err.Error()
		return out, nil
	}
	out.DockerRef = r
	out.Suggest = wire.DockerSpec{DockerRef: r, Vars: []wire.EnvVar{}, HealthSecs: 90}
	for _, c := range l {
		if e := dbEngine(c); e != "" {
			out.Databases = append(out.Databases, c.service())
		}
		for _, m := range c.Mounts {
			if m.Type == "bind" && !inside(r.Dir, m.Source) && !slices.Contains(out.Outside, m.Source) {
				out.Outside = append(out.Outside, m.Source)
			}
		}
	}
	vols, err := volumes(ctx, r.Project)
	if err != nil {
		return nil, err
	}
	for _, v := range vols {
		out.Volumes = append(out.Volumes, v.Name)
	}
	f, err := readCompose(ctx, r)
	if err != nil {
		out.Problem = err.Error()
		return out, nil
	}
	for n, s := range f.Services {
		out.Services = append(out.Services, wire.DockerService{Name: n, Image: s.Image, Profiles: append([]string{}, s.Profiles...), Build: len(s.Build) > 0 && string(s.Build) != "null"})
		if n == "migrate" || n == "migrations" || n == "migration" {
			out.Suggest.Migrate = n
		}
	}
	slices.SortFunc(out.Services, func(a, b wire.DockerService) int { return strings.Compare(a.Name, b.Name) })
	in, err := inspect(ctx, l)
	if err != nil {
		return nil, err
	}
	vars, tag, missing, err := activeRelease(ctx, out.Suggest, f, in)
	if err != nil {
		out.Problem = err.Error()
		return out, nil
	}
	out.Version, out.Suggest.VersionVar, out.MissingServices = vars[tag], tag, missing
	if v, ok := vars[tag]; ok && v == "" {
		out.VersionConflict = true
	}
	env, _ := parseDotenv(readFile(r.EnvFile()))
	for k, v := range vars {
		if k != tag && v != "" && !slices.ContainsFunc(env, func(e wire.EnvVar) bool { return e.Key == k }) {
			out.Suggest.Vars = append(out.Suggest.Vars, wire.EnvVar{Key: k, Value: v})
		}
	}
	slices.SortFunc(out.Suggest.Vars, func(a, b wire.EnvVar) int { return strings.Compare(a.Key, b.Key) })
	for _, p := range []string{"*.sh", "scripts/*.sh", "ops/*.sh"} {
		m, _ := filepath.Glob(filepath.Join(r.Dir, p))
		for _, s := range m {
			s, _ = filepath.Rel(r.Dir, s)
			out.Scripts = append(out.Scripts, s)
			switch filepath.Base(s) {
			case "deploy.sh":
				out.Suggest.Script = s
			case "rollback.sh":
				out.Suggest.Back = s
			}
		}
	}
	if out.Suggest.Script == "" {
		out.Suggest.Back = ""
	}
	return out, nil
}

func inside(dir, p string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

type volume struct{ Name, Mountpoint, Driver string }

func volumes(ctx context.Context, project string) ([]volume, error) {
	f, _ := json.Marshal(map[string][]string{"label": {projectKey + "=" + project}})
	var out struct{ Volumes []volume }
	err := dockerAPI(ctx, "GET", "/volumes?filters="+url.QueryEscape(string(f)), &out)
	slices.SortFunc(out.Volumes, func(a, b volume) int { return strings.Compare(a.Name, b.Name) })
	return out.Volumes, err
}

// targets finds the containers an action or a log is about.
func targets(ctx context.Context, project, target string) ([]container, error) {
	if project != "" && !wire.ValidProject(project) || target != "" && !wire.ValidService(target) || project+target == "" {
		return nil, errors.New("pick a container")
	}
	l, err := containers(ctx, project)
	if err != nil {
		return nil, err
	}
	l = slices.DeleteFunc(l, func(c container) bool {
		return target != "" && c.service() != target && c.name() != target && !strings.HasPrefix(c.ID, target)
	})
	if len(l) == 0 {
		return nil, errors.New("that container isn't there any more")
	}
	return l, nil
}

func (a *Agent) dockerLogs(ctx context.Context, r wire.DockerAction, emit func(any) error) error {
	l, err := targets(ctx, r.Project, r.Target)
	if err != nil {
		return err
	}
	width := 0
	for _, c := range l {
		width = max(width, len(first(c.service(), c.name())))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad error
	for _, c := range l {
		wg.Go(func() {
			tag := ""
			if len(l) > 1 {
				tag = fmt.Sprintf("%-*s | ", width, first(c.service(), c.name()))
			}
			err := stream(ctx, func(s string) {
				mu.Lock()
				defer mu.Unlock()
				_ = emit(wire.LogLine{Line: tag + s})
			}, "docker", "logs", "--follow", "--tail", strconv.Itoa(max(30, 300/len(l))), c.ID)
			if err != nil && ctx.Err() == nil {
				mu.Lock()
				bad = err
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return bad
}

func (a *Agent) dockerAction(ctx context.Context, r wire.DockerAction) error {
	if r.Action != "start" && r.Action != "stop" && r.Action != "restart" {
		return errors.New("pick start, stop or restart")
	}
	unlock, err := a.lock("docker/" + r.Project)
	if err != nil {
		return err
	}
	defer unlock()
	l, err := targets(ctx, r.Project, r.Target)
	if err != nil {
		return err
	}
	if r.Action == "restart" && r.Target == "" { // jobs that ran once and ended stay ended
		l = slices.DeleteFunc(l, func(c container) bool { return c.State == "exited" && strings.HasPrefix(c.Status, "Exited (0)") })
	}
	if r.Action == "stop" && r.Project != "" { // the next start of the agent must not undo this
		os.Remove(a.markFile(r.Project))
	}
	var wg sync.WaitGroup
	errs := make([]error, len(l))
	for i, c := range l {
		wg.Go(func() { errs[i] = dockerAPI(ctx, "POST", "/containers/"+c.ID+"/"+r.Action, nil) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// dockerDown names containers that keep failing.
func dockerDown(ctx context.Context) []string {
	if !exists(dockerSock) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	l, err := containers(ctx, "")
	if err != nil {
		return nil
	}
	var out []string
	for _, c := range l {
		if c.State == "restarting" || c.State == "dead" || c.State == "running" && c.health() == "unhealthy" {
			out = append(out, "docker container "+c.name())
		}
	}
	return out
}
