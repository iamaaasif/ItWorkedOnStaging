package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Layout of one app:
//
//	/srv/iwos/apps/<app>/releases/r-0001   one folder per deploy, owned by the app
//	/srv/iwos/apps/<app>/shared            files that outlive deploys, owned by the app
//	/srv/iwos/apps/<app>/current           link to the live release
//	/srv/iwos/apps/<app>/slots/<port>      link to the release each port runs
//	/var/lib/iwos-agent/apps/<app>/        deploy key, env files, start scripts
//
// An app owns two neighbouring ports. A new release starts on the idle one, is
// health-checked there, and only then takes over.

const keepReleases = 5

// appState is what the agent remembers about an app between restarts.
type appState struct {
	Live     string `json:"live"`
	Port     int    `json:"port"` // the port the live release runs on
	Node     string `json:"node"`
	BasePort int    `json:"basePort"`
	Kind     string `json:"kind,omitempty"`
	PHP      string `json:"php,omitempty"`
	// DBs are the app's databases on this server. They go when the app does.
	DBs []string `json:"dbs,omitempty"`
}

func (st appState) node() bool { return st.Kind == "" || st.Kind == wire.KindNode }

func (a *Agent) appDir(app string) string   { return filepath.Join(a.AppsDir, app) }
func (a *Agent) stateDir(app string) string { return filepath.Join(a.StateDir, "apps", app) }
func appUser(app string) string             { return "iwos-" + app }
func unitFile(app string) string            { return "/etc/systemd/system/iwos-" + app + "@.service" }
func unit(app string, port int) string      { return fmt.Sprintf("iwos-%s@%d.service", app, port) }

func (a *Agent) lock(app string) (func(), error) {
	v, _ := a.locks.LoadOrStore(app, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	if !mu.TryLock() {
		return nil, errors.New("another change to this app is still running")
	}
	return mu.Unlock, nil
}

func (a *Agent) loadState(app string) (appState, error) {
	var st appState
	b, err := os.ReadFile(filepath.Join(a.stateDir(app), "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return st, fmt.Errorf("%s isn't set up on this server", app)
	}
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

func (a *Agent) saveState(app string, st appState) error {
	b, _ := json.Marshal(st)
	return writeAtomic(filepath.Join(a.stateDir(app), "state.json"), b, 0o600, 0, 0)
}

func ids(app string) (uid, gid int, err error) {
	u, err := user.Lookup(appUser(app))
	if err != nil {
		return 0, 0, err
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// provision prepares the user, folders and deploy key. Safe to repeat.
func (a *Agent) provision(ctx context.Context, s wire.AppSpec) (*wire.ProvisionResult, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	unlock, err := a.lock(s.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()

	dir, state := a.appDir(s.Name), a.stateDir(s.Name)
	if _, err := user.Lookup(appUser(s.Name)); err != nil {
		if _, err := run(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", filepath.Join(dir, "shared"), "--shell", "/usr/sbin/nologin", "--", appUser(s.Name)); err != nil {
			return nil, err
		}
	}
	uid, gid, err := ids(s.Name)
	if err != nil {
		return nil, err
	}
	for _, d := range []struct {
		path     string
		mode     os.FileMode
		uid, gid int
	}{
		{filepath.Dir(a.AppsDir), 0o755, 0, 0},
		{a.AppsDir, 0o755, 0, 0},
		{dir, 0o750, 0, gid},
		{filepath.Join(dir, "slots"), 0o755, 0, 0},
		{filepath.Join(dir, ".trash"), 0o700, 0, 0},
		{filepath.Join(dir, "releases"), 0o750, uid, gid},
		{filepath.Join(dir, "shared"), 0o750, uid, gid},
		{a.StateDir, 0o711, 0, 0},
		{filepath.Dir(state), 0o711, 0, 0},
		{state, 0o711, 0, 0},
	} {
		if err := os.MkdirAll(d.path, 0o700); err != nil {
			return nil, err
		}
		if err := errors.Join(os.Lchown(d.path, d.uid, d.gid), os.Chmod(d.path, d.mode)); err != nil {
			return nil, err
		}
	}
	var need []string
	for bin, pkg := range map[string]string{"/usr/bin/git": "git", "/usr/bin/ssh-keygen": "openssh-client", "/usr/bin/xz": "xz-utils"} {
		if !exists(bin) {
			need = append(need, pkg)
		}
	}
	if len(need) > 0 {
		quiet := func(string) {}
		if err := errors.Join(apt(ctx, quiet, "update"), aptInstall(ctx, quiet, need...)); err != nil {
			return nil, err
		}
	}
	key := filepath.Join(state, "deploy_key")
	if _, err := os.Stat(key); errors.Is(err, os.ErrNotExist) {
		if _, err := run(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "iwos-"+s.Name, "-f", key); err != nil {
			return nil, err
		}
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		return nil, err
	}
	if _, err := a.loadState(s.Name); err != nil {
		if err := a.saveState(s.Name, appState{BasePort: s.Port, Kind: s.Kind, PHP: s.PHP}); err != nil {
			return nil, err
		}
	}
	if !s.IsNode() {
		if err := a.prepareWeb(ctx, s, uid, gid); err != nil {
			return nil, err
		}
	}
	return &wire.ProvisionResult{DeployKey: strings.TrimSpace(string(pub))}, nil
}

// timed runs one named step and reports how long it took.
func timed(emit func(any) error, step string, fn func(line func(string)) error) error {
	start := time.Now()
	_ = emit(wire.Progress{Step: step})
	err := fn(func(l string) { _ = emit(wire.Progress{Step: step, Line: l}) })
	if err != nil {
		return fmt.Errorf("%s failed: %w", step, err)
	}
	_ = emit(wire.Progress{Step: step, Done: true, Ms: time.Since(start).Milliseconds()})
	return nil
}

func (a *Agent) deploy(ctx context.Context, d wire.Deploy, emit func(any) error) (*wire.ReleaseInfo, error) {
	if err := d.Spec.Validate(); err != nil {
		return nil, err
	}
	if !wire.ValidRelease(d.Release) {
		return nil, errors.New("bad release name")
	}
	if !d.Spec.IsNode() && !d.Spec.FromGit() {
		return nil, errors.New("this app has no Git repository to deploy from")
	}
	app := d.Spec.Name
	unlock, err := a.lock(app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := a.loadState(app)
	if err != nil {
		return nil, err
	}
	uid, gid, err := ids(app)
	if err != nil {
		return nil, err
	}
	rel := filepath.Join(a.appDir(app), "releases", d.Release)
	if err := os.Mkdir(rel, 0o750); err != nil {
		return nil, err
	}
	live := false
	mark := filepath.Join(a.stateDir(app), "deploying")
	if err := writeAtomic(mark, []byte(d.Release), 0o600, 0, 0); err != nil {
		os.Remove(rel)
		return nil, err
	}
	defer func() {
		if !live {
			os.RemoveAll(rel) // a failed deploy leaves nothing behind
		}
		os.Remove(mark)
	}()
	if err := os.Lchown(rel, uid, gid); err != nil {
		return nil, err
	}

	if d.Spec.Install+d.Spec.Build != "" {
		a.roomyMemory(ctx, emit)
	}
	info := &wire.ReleaseInfo{Release: d.Release}
	state := a.stateDir(app)
	err = timed(emit, "Fetch", func(line func(string)) error {
		// Only this step can read the deploy key; build scripts never see it.
		script := `set -eu
export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_NOSYSTEM=1
export GIT_SSH_COMMAND="ssh -i $CREDENTIALS_DIRECTORY/deploy_key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=$4"
git clone --quiet --depth 1 --single-branch --branch "$2" -- "$1" "$3"
cd "$3"
git log -1 --format='iwos-commit %H %s'
rm -rf .git
`
		return a.sandbox(ctx, app, "fetch", script, rel, "", func(l string) {
			if c, ok := strings.CutPrefix(l, "iwos-commit "); ok {
				info.Commit, info.Subject, _ = strings.Cut(c, " ")
				l = info.Commit[:min(9, len(info.Commit))] + " " + info.Subject
			}
			line(l)
		}, []string{"LoadCredential=deploy_key:" + filepath.Join(state, "deploy_key")},
			d.Spec.Repo, d.Spec.Branch, rel, filepath.Join(a.appDir(app), "releases", ".known_hosts"))
	})
	if err != nil {
		return nil, err
	}

	node := "/usr/local"
	if d.Spec.Node != "" {
		err = timed(emit, "Node "+d.Spec.Node, func(line func(string)) (err error) {
			node, err = a.ensureNode(ctx, d.Spec.Node, line)
			return
		})
		if err != nil {
			return nil, err
		}
	}
	env, err := envFile(d.Env)
	if err != nil {
		return nil, err
	}
	envPath := filepath.Join(state, "env-build")
	if err := writeAtomic(envPath, env, 0o600, 0, 0); err != nil {
		return nil, err
	}
	defer os.Remove(envPath)
	for _, s := range []struct{ name, cmd string }{{"Install", d.Spec.Install}, {"Build", d.Spec.Build}} {
		if strings.TrimSpace(s.cmd) == "" {
			continue
		}
		err = timed(emit, s.name, func(line func(string)) error {
			line("$ " + s.cmd)
			// npm leaves out devDependencies when NODE_ENV is production, but
			// that is where build tools live.
			script := "set -e\nexport PATH=" + node + "/bin:$PATH CI=1 NPM_CONFIG_INCLUDE=dev NPM_CONFIG_UPDATE_NOTIFIER=false GIT_COMMIT=" + info.Commit + "\n" + s.cmd + "\n"
			return a.sandbox(ctx, app, strings.ToLower(s.name), script, rel, envPath, line, nil)
		})
		if err != nil {
			return nil, err
		}
	}
	syscall.Sync() // a power cut right after this must not leave half-written files live
	if d.Spec.IsNode() {
		err = a.takeOver(ctx, d.Spec, &st, d.Release, node, env, emit)
	} else {
		if _, err := os.Stat(filepath.Join(rel, d.Spec.Public)); err != nil {
			return nil, fmt.Errorf("the build has no folder called %q to serve", d.Spec.Public)
		}
		err = a.publish(ctx, d.Spec, &st, d.Release, d.Env, emit)
	}
	if err != nil {
		return nil, err
	}
	live = true
	if d.Spec.IsNode() {
		if err := a.applyCron(ctx, d.Spec, d.Env, gid); err != nil {
			_ = emit(wire.Progress{Step: "Schedules", Line: "Warning: " + err.Error()})
		}
	}
	a.prune(app, st)
	return info, nil
}

// recover tidies up after an agent that was killed, or a server that lost
// power, in the middle of a deploy: what was live stays live.
func (a *Agent) recover(ctx context.Context) {
	_, _ = run(ctx, "systemctl", "stop", "iwos-build-*")
	marks, _ := filepath.Glob(filepath.Join(a.StateDir, "apps", "*", "deploying"))
	for _, mark := range marks {
		app, rel := filepath.Base(filepath.Dir(mark)), readFile(mark)
		st, err := a.loadState(app)
		if err != nil || !wire.ValidRelease(rel) {
			continue
		}
		a.Log.Warn("a deploy was cut off", "app", app, "release", rel, "live", st.Live)
		if st.Port != 0 {
			if err := a.pointWeb(ctx, app, st.Port, func(string) {}); err != nil {
				a.Log.Error("recover", "app", app, "err", err)
				continue
			}
			for _, port := range []int{st.BasePort, st.BasePort + 1} {
				if port != st.Port {
					_, _ = run(ctx, "systemctl", "disable", "--now", "--quiet", "--", unit(app, port))
				}
			}
		} else if st.Kind == "" || st.Kind == wire.KindNode {
			_, _ = run(ctx, "systemctl", "stop", "--", unit(app, st.BasePort)) // its first deploy
		}
		if st.Live != rel {
			if st.Live != "" {
				_ = relink("releases/"+st.Live, filepath.Join(a.appDir(app), "current"))
			}
			os.RemoveAll(filepath.Join(a.appDir(app), "releases", rel))
		}
		os.Remove(filepath.Join(filepath.Dir(mark), "env-build"))
		os.Remove(mark)
	}
}

// activate starts a release that is already here: a rollback, or a restart
// that also applies new env vars.
func (a *Agent) activate(ctx context.Context, d wire.Activate, emit func(any) error) (*wire.ReleaseInfo, error) {
	if err := d.Spec.Validate(); err != nil {
		return nil, err
	}
	app := d.Spec.Name
	unlock, err := a.lock(app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := a.loadState(app)
	if err != nil {
		return nil, err
	}
	rel := d.Release
	if rel == "" {
		rel = st.Live
	}
	if !d.Spec.IsNode() && (rel == "" || !d.Spec.FromGit()) {
		if d.Spec.FromGit() {
			return nil, errors.New("nothing has been deployed yet")
		}
		return &wire.ReleaseInfo{}, a.publish(ctx, d.Spec, &st, "", d.Env, emit)
	}
	if rel == "" {
		return nil, errors.New("nothing has been deployed yet")
	}
	if !wire.ValidRelease(rel) {
		return nil, errors.New("bad release name")
	}
	if _, err := os.Stat(filepath.Join(a.appDir(app), "releases", rel)); err != nil {
		return nil, fmt.Errorf("release %s is no longer on the server", rel)
	}
	if !d.Spec.IsNode() {
		return &wire.ReleaseInfo{Release: rel}, a.publish(ctx, d.Spec, &st, rel, d.Env, emit)
	}
	node, err := a.ensureNode(ctx, d.Spec.Node, func(l string) { _ = emit(wire.Progress{Step: "Node", Line: l}) })
	if err != nil {
		return nil, err
	}
	env, err := envFile(d.Env)
	if err != nil {
		return nil, err
	}
	if err := a.takeOver(ctx, d.Spec, &st, rel, node, env, emit); err != nil {
		return nil, err
	}
	if _, gid, err := ids(app); err == nil {
		if err := a.applyCron(ctx, d.Spec, d.Env, gid); err != nil {
			_ = emit(wire.Progress{Step: "Schedules", Line: "Warning: " + err.Error()})
		}
	}
	return &wire.ReleaseInfo{Release: rel}, nil
}

// takeOver starts a release on the idle port, checks it, moves traffic, and
// stops the old one. Until the switch nothing live is touched.
func (a *Agent) takeOver(ctx context.Context, s wire.AppSpec, st *appState, rel, node string, env []byte, emit func(any) error) error {
	app, dir, state := s.Name, a.appDir(s.Name), a.stateDir(s.Name)
	_, gid, err := ids(app)
	if err != nil {
		return err
	}
	old := st.Port
	port := s.Port
	if old == s.Port {
		port = s.Port + 1
	}
	u := unit(app, port)
	stopNew := func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = run(c, "systemctl", "stop", "--", u)
		_, _ = run(c, "systemctl", "reset-failed", "--", u)
	}

	err = timed(emit, "Health check", func(line func(string)) error {
		stopNew() // left over from an interrupted deploy
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
			return fmt.Errorf("port %d is in use by something else", port)
		} else {
			l.Close()
		}
		start := fmt.Sprintf("export PATH=%s/bin:$PATH PORT=%d HOST=127.0.0.1\n%s\n", node, port, s.Start)
		if err := errors.Join(
			relink("../releases/"+rel, filepath.Join(dir, "slots", strconv.Itoa(port))),
			writeAtomic(filepath.Join(state, fmt.Sprintf("env-%d", port)), env, 0o600, 0, 0),
			writeAtomic(filepath.Join(state, fmt.Sprintf("start-%d.sh", port)), []byte(start), 0o640, 0, gid),
			writeAtomic(unitFile(app), a.unitText(s), 0o644, 0, 0),
		); err != nil {
			return err
		}
		if _, err := run(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
		if _, err := run(ctx, "systemctl", "start", "--", u); err != nil {
			return err
		}
		line(fmt.Sprintf("Started %s on 127.0.0.1:%d", rel, port))
		return waitHealthy(ctx, s, u, port, line)
	})
	if err != nil {
		stopNew()
		return err
	}

	// From here on finish the job even if the panel goes away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	return timed(emit, "Switch traffic", func(line func(string)) error {
		if err := a.pointWeb(ctx, app, port, line); err != nil {
			stopNew()
			return err
		}
		prev := *st
		st.Live, st.Port, st.Node, st.BasePort = rel, port, s.Node, s.Port
		if err := a.saveState(app, *st); err != nil {
			*st = prev
			return err
		}
		if err := relink("releases/"+rel, filepath.Join(dir, "current")); err != nil {
			line("Warning: couldn't update the current link: " + err.Error())
		}
		if _, err := run(ctx, "systemctl", "enable", "--quiet", "--", u); err != nil {
			line("Warning: the app won't start by itself after a reboot: " + err.Error())
		}
		if old != 0 && old != port {
			if prev.Live != "" {
				time.Sleep(a.Drain) // let open requests finish
			}
			ou := unit(app, old)
			_, err1 := run(ctx, "systemctl", "disable", "--quiet", "--", ou)
			_, err2 := run(ctx, "systemctl", "stop", "--", ou)
			if err := errors.Join(err1, err2); err != nil {
				line("Warning: the previous process didn't stop cleanly: " + err.Error())
			}
		}
		line(rel + " is live")
		return nil
	})
}

func (a *Agent) unitText(s wire.AppSpec) []byte {
	dir, state := a.appDir(s.Name), a.stateDir(s.Name)
	return fmt.Appendf(nil, `# Managed by iwos-agent. Changes here are overwritten.
[Unit]
Description=%[1]s (port %%i)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=300
StartLimitBurst=20

[Service]
User=%[2]s
Group=%[2]s
WorkingDirectory=%[3]s/slots/%%i
Environment=NODE_ENV=production HOME=%[3]s/shared
EnvironmentFile=%[4]s/env-%%i
ExecStart=/bin/bash %[4]s/start-%%i.sh
Restart=always
RestartSec=2
SuccessExitStatus=143
TimeoutStopSec=30
MemoryMax=%[5]dM
TasksMax=512
UMask=0027
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectControlGroups=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
RestrictSUIDSGID=yes
LockPersonality=yes
CapabilityBoundingSet=
ReadWritePaths=%[3]s/releases %[3]s/shared

[Install]
WantedBy=multi-user.target
`, s.Name, appUser(s.Name), dir, state, s.MemoryMB)
}

// sandbox runs one script as the app's own user in a throwaway systemd unit
// that can write only to the app's folders.
func (a *Agent) sandbox(ctx context.Context, app, step, script, workdir, env string, line func(string), props []string, args ...string) error {
	_, gid, err := ids(app)
	if err != nil {
		return err
	}
	file := filepath.Join(a.stateDir(app), "step-"+step+".sh")
	if err := writeAtomic(file, []byte(script), 0o640, 0, gid); err != nil {
		return err
	}
	defer os.Remove(file)
	dir := a.appDir(app)
	u := fmt.Sprintf("iwos-build-%s-%s.service", app, step)
	argv := []string{"--quiet", "--pipe", "--wait", "--collect", "--unit=" + u}
	props = append([]string{
		"User=" + appUser(app), "Group=" + appUser(app), "WorkingDirectory=" + workdir, "UMask=0027",
		"NoNewPrivileges=yes", "PrivateTmp=yes", "ProtectSystem=strict", "ProtectHome=yes",
		"ReadWritePaths=" + dir + "/releases " + dir + "/shared", "RuntimeMaxSec=1800",
		// A build that is too big for the server is what gets stopped, not the live apps or the database.
		"OOMScoreAdjust=800", "CPUWeight=50",
	}, props...)
	if env != "" {
		props = append(props, "EnvironmentFile="+env)
	}
	// Without a limit, a build on a small server pushes everything else out of
	// memory and the server stops answering. This way it uses what is free, then
	// swap, and only the build stops when that isn't enough.
	free := freeMB()
	if free > 0 {
		props = append(props, fmt.Sprintf("MemoryMax=%dM", max(96, free-max(48, free/20))))
	}
	for _, p := range props {
		argv = append(argv, "-p", p)
	}
	argv = append(argv, "-E", "HOME="+dir+"/shared")
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "GIT_SSL_CAINFO"} {
		if v := os.Getenv(k); v != "" { // servers behind an outbound proxy
			argv = append(argv, "-E", k+"="+v)
		}
	}
	argv = append(append(argv, "--", "/bin/bash", file), args...)
	stop := context.AfterFunc(ctx, func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = run(c, "systemctl", "stop", "--", u)
	})
	defer stop()
	_, _ = run(ctx, "systemctl", "stop", "--", u) // left over from an agent that was killed
	before, last, reason := oomKills(), "", false
	if err := stream(ctx, func(l string) {
		// Git and others say what went wrong first, and end with general advice.
		if t := strings.TrimSpace(l); t != "" && !reason {
			last, reason = t, reReason.MatchString(t)
		}
		line(l)
	}, "systemd-run", argv...); err != nil {
		if ctx.Err() == nil && oomKills() > before {
			return fmt.Errorf("the server ran out of memory (it has %s, and %d MB was free). Add swap in the server's security settings, or use a bigger server: %w", memorySize(), free, err)
		}
		if ctx.Err() == nil && last != "" {
			return fmt.Errorf("%s (%w)", last[:min(300, len(last))], err)
		}
		return err
	}
	return nil
}

var reReason = regexp.MustCompile(`(?i)^(fatal|error): `)

func freeMB() (n int) {
	for l := range strings.Lines(readFile("/proc/meminfo")) {
		_, _ = fmt.Sscanf(l, "MemAvailable: %d kB", &n)
	}
	return n >> 10
}

// oomKills counts the programs the kernel stopped since boot for lack of memory.
func oomKills() (n int) {
	for l := range strings.Lines(readFile("/proc/vmstat")) {
		if v, ok := strings.CutPrefix(l, "oom_kill "); ok {
			n, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	return
}

// waitHealthy waits until the app answers, and gives up early if it keeps
// crashing. On failure it shows the app's own last words.
func waitHealthy(ctx context.Context, s wire.AppSpec, u string, port int, line func(string)) error {
	client := &http.Client{Timeout: 3 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(time.Duration(s.HealthSecs) * time.Second)
	last, before := "no answer", oomKills()
	for {
		if s.HealthPath == "" {
			if c, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
				c.Close()
				line("Accepts connections on " + addr)
				return nil
			}
		} else if res, err := client.Get("http://" + addr + s.HealthPath); err == nil {
			res.Body.Close()
			last = "answered " + res.Status
			if res.StatusCode < 400 {
				line(fmt.Sprintf("GET %s%s: %s", addr, s.HealthPath, res.Status))
				return nil
			}
		}
		p, err := show(ctx, u, "ActiveState", "NRestarts")
		if err != nil {
			return err
		}
		n, _ := strconv.Atoi(p["NRestarts"])
		crashed := p["ActiveState"] == "failed" || n >= 2
		if crashed {
			last = "the app keeps crashing"
			if oomKills() > before {
				last = fmt.Sprintf("the app ran out of memory. It may use %d MB, and the server has %s", s.MemoryMB, memorySize())
			}
		}
		if crashed || time.Now().After(deadline) {
			tail, _ := run(ctx, "journalctl", "--no-pager", "-o", "cat", "-n", "30", "-u", u)
			for l := range strings.Lines(tail) {
				line(strings.TrimRight(l, "\n"))
			}
			return errors.New(last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// pointWeb sends the app's traffic to a port. Sites refer to one small file per
// app, so that is all a deploy has to change.
func (a *Agent) pointWeb(ctx context.Context, app string, port int, line func(string)) error {
	a.nginxMu.Lock()
	defer a.nginxMu.Unlock()
	if exists(caddyApp(app)) {
		if err := changeCaddy(ctx, map[string]fileChange{caddyApp(app): caddyPort(port)}); err != nil {
			return err
		}
		line(fmt.Sprintf("Caddy now sends traffic to port %d", port))
		return nil
	}
	if c, _ := findCaddy(ctx); c != nil || !exists(nginxConf) {
		line("No domain points here yet, so only the local port changed")
		return nil
	}
	if err := changeFiles(map[string]fileChange{upstreamFile(app): {upstreamText(app, port), 0o644}}, func() error { return reloadNginx(ctx) }); err != nil {
		return err
	}
	line(fmt.Sprintf("Nginx now sends traffic to port %d", port))
	return nil
}

func (a *Agent) releases(app string) []string {
	out := []string{}
	es, _ := os.ReadDir(filepath.Join(a.appDir(app), "releases"))
	for _, e := range es {
		if e.IsDir() && wire.ValidRelease(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Slice(out, func(i, j int) bool { // newest first, r-10000 after r-9999
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] > out[j]
	})
	return out
}

func (a *Agent) prune(app string, st appState) {
	kept := 0
	for _, r := range a.releases(app) {
		if r == st.Live || kept < keepReleases {
			kept++
			continue
		}
		os.RemoveAll(filepath.Join(a.appDir(app), "releases", r))
	}
}

func (a *Agent) appStatus(ctx context.Context, app string) (*wire.AppStatus, error) {
	if !wire.ValidName(app) {
		return nil, errors.New("bad app name")
	}
	st, err := a.loadState(app)
	if err != nil {
		return nil, err
	}
	out := &wire.AppStatus{State: "new", Release: st.Live, Port: st.Port, Node: st.Node, Releases: a.releases(app)}
	if !st.node() {
		out.Port = 0
		service := "nginx"
		if st.PHP != "" {
			service = phpService(st.PHP)
			if !exists(poolFile(st.PHP, app)) {
				return out, nil
			}
		}
		p, err := show(ctx, service, "ActiveState", "ActiveEnterTimestamp")
		if err != nil {
			return nil, err
		}
		out.Since, out.State = p["ActiveEnterTimestamp"], "running"
		if p["ActiveState"] != "active" {
			out.State = "failed"
		}
		return out, nil
	}
	if st.Live == "" {
		return out, nil
	}
	p, err := show(ctx, unit(app, st.Port), "ActiveState", "SubState", "MemoryCurrent", "ActiveEnterTimestamp", "NRestarts")
	if err != nil {
		return nil, err
	}
	out.Memory, out.Since = memory(p), p["ActiveEnterTimestamp"]
	out.Restarts, _ = strconv.Atoi(p["NRestarts"])
	switch {
	case p["ActiveState"] == "active":
		out.State = "running"
	case p["ActiveState"] == "failed" || p["SubState"] == "auto-restart":
		out.State = "failed"
	default:
		out.State = "stopped"
	}
	return out, nil
}

func (a *Agent) appLogs(ctx context.Context, app string, emit func(any) error) error {
	if !wire.ValidName(app) {
		return errors.New("bad app name")
	}
	st, err := a.loadState(app)
	if err != nil {
		return err
	}
	if !st.node() {
		if err := a.webLogs(ctx, app, emit); ctx.Err() == nil {
			return err
		}
		return nil
	}
	err = stream(ctx, func(l string) { _ = emit(wire.LogLine{Line: l}) },
		"journalctl", "--no-pager", "-o", "short-iso", "--no-hostname", "-n", "200", "-f", "-u", "iwos-"+app+"@*")
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// trashApp stops an app and sets it aside. Everything needed to bring it back
// is kept for wire.TrashDays.
func (a *Agent) trashApp(ctx context.Context, app string) error {
	if !wire.ValidName(app) {
		return errors.New("bad app name")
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
	bin := filepath.Join(a.TrashDir, app)
	if _, err := os.Stat(bin); err == nil {
		return fmt.Errorf("an earlier %s is still in the trash", app)
	}
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return err
	}
	os.Remove(cronFile(app))
	if st.PHP != "" {
		os.Remove(poolFile(st.PHP, app))
		_, _ = run(ctx, "systemctl", "reload-or-restart", phpService(st.PHP))
	}
	if st.node() && st.BasePort != 0 {
		for _, p := range []int{st.BasePort, st.BasePort + 1} {
			_, _ = run(ctx, "systemctl", "disable", "--now", "--quiet", "--", unit(app, p))
			_, _ = run(ctx, "systemctl", "reset-failed", "--", unit(app, p))
		}
	}
	if err := os.Rename(a.appDir(app), filepath.Join(bin, "files")); err != nil {
		return err
	}
	if err := moveDir(ctx, a.stateDir(app), filepath.Join(bin, "state")); err != nil {
		return errors.Join(err, os.Rename(filepath.Join(bin, "files"), a.appDir(app)))
	}
	os.Remove(unitFile(app))
	_, _ = run(ctx, "systemctl", "daemon-reload")
	return os.WriteFile(filepath.Join(bin, "at"), []byte(time.Now().UTC().Format(time.RFC3339)), 0o600)
}

func (a *Agent) restoreApp(ctx context.Context, d wire.Activate, emit func(any) error) (*wire.ReleaseInfo, error) {
	app := d.Spec.Name
	if err := d.Spec.Validate(); err != nil {
		return nil, err
	}
	bin := filepath.Join(a.TrashDir, app)
	if _, err := os.Stat(filepath.Join(bin, "files")); err != nil {
		return nil, fmt.Errorf("%s isn't in the trash any more", app)
	}
	if _, err := os.Stat(a.appDir(app)); err == nil {
		return nil, fmt.Errorf("there is already an app called %s", app)
	}
	unlock, err := a.lock(app)
	if err != nil {
		return nil, err
	}
	err = errors.Join(os.Rename(filepath.Join(bin, "files"), a.appDir(app)), moveDir(ctx, filepath.Join(bin, "state"), a.stateDir(app)))
	unlock()
	if err != nil {
		return nil, err
	}
	os.RemoveAll(bin)
	st, err := a.loadState(app)
	if err != nil || st.Live == "" && (st.node() || d.Spec.FromGit()) {
		return &wire.ReleaseInfo{}, err
	}
	return a.activate(ctx, wire.Activate{Spec: d.Spec, Env: d.Env}, emit)
}

// moveDir also works between file systems, unlike a rename.
func moveDir(ctx context.Context, from, to string) error {
	_, err := run(ctx, "mv", "-T", "--", from, to)
	return err
}

// emptyTrash purges what has been in the trash long enough.
func (a *Agent) emptyTrash(ctx context.Context) {
	limit := time.Now().AddDate(0, 0, -wire.TrashDays)
	es, _ := os.ReadDir(a.TrashDir)
	for _, e := range es {
		at, err := time.Parse(time.RFC3339, readFile(filepath.Join(a.TrashDir, e.Name(), "at")))
		if err != nil || at.After(limit) || !wire.ValidName(e.Name()) {
			continue
		}
		var st appState
		_ = json.Unmarshal([]byte(readFile(filepath.Join(a.TrashDir, e.Name(), "state/state.json"))), &st)
		for _, db := range st.DBs {
			if err := dropLocalDB(ctx, db); err != nil {
				a.Log.Error("purge failed", "database", db, "err", err)
			}
		}
		if err := os.RemoveAll(filepath.Join(a.TrashDir, e.Name())); err != nil {
			a.Log.Error("purge failed", "app", e.Name(), "err", err)
			continue
		}
		if _, err := os.Stat(a.appDir(e.Name())); err != nil {
			a.dropSites(ctx, e.Name())
			_, _ = run(ctx, "userdel", "--", appUser(e.Name()))
		}
		a.Log.Info("purged from trash", "app", e.Name())
	}
	purgeMail(limit)
	a.emptyDockerTrash(limit)
	apps, _ := os.ReadDir(a.AppsDir)
	for _, e := range apps {
		if f, err := a.openApp(e.Name()); err == nil {
			f.purge(limit)
			f.Close()
		}
	}
}

// envFile writes variables the way systemd's EnvironmentFile reads them.
func envFile(vars []wire.EnvVar) ([]byte, error) {
	var b bytes.Buffer
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")
	for _, v := range vars {
		if !wire.ValidEnvKey(v.Key) {
			return nil, fmt.Errorf("%q isn't a valid variable name", v.Key)
		}
		if v.Key == "PORT" || v.Key == "HOST" { // the panel decides where an app listens
			continue
		}
		if strings.ContainsRune(v.Value, 0) || !utf8.ValidString(v.Value) {
			return nil, fmt.Errorf("the value of %s has characters that can't go in an env var", v.Key)
		}
		fmt.Fprintf(&b, "%s=\"%s\"\n", v.Key, esc.Replace(v.Value))
	}
	return b.Bytes(), nil
}
