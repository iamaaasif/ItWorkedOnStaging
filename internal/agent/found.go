package agent

import (
	"archive/zip"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// runApps are the apps under PM2 and people's own services.
func (a *Agent) runApps(ctx context.Context) ([]wire.RunApp, error) {
	out := []wire.RunApp{}
	ps, ls := processes(), listeners(ctx)
	for _, d := range pm2Daemons(ps) {
		l, err := d.list(ctx)
		if err != nil {
			a.Log.Info("no list from PM2", "home", d.home, "err", err)
			continue
		}
		for _, p := range l {
			i := slices.IndexFunc(out, func(x wire.RunApp) bool {
				return x.Runner == wire.RunnerPM2 && x.Home == d.home && x.Name == p.Name
			})
			if i < 0 {
				i = len(out)
				out = append(out, wire.RunApp{RunRef: wire.RunRef{Runner: wire.RunnerPM2, Home: d.home, Name: p.Name}, User: d.user, Dir: p.Env.Dir, Start: p.Env.Script, State: pm2State(p), Reload: true, Ports: []int{}, LogFiles: true})
			}
			x := &out[i]
			x.Count++
			x.Restarts += p.Env.Restarts
			x.Reload = x.Reload && p.Env.Mode == "cluster_mode"
			if s := pm2State(p); s != x.State { // the worst of them
				x.State = []string{"failed", "stopped", "starting", "running"}[min(rankState(s), rankState(x.State))]
			}
			if p.PID > 0 {
				var f foundProc
				f.measure(ps, ls, p.PID)
				x.Memory += f.Memory
				for _, port := range f.Ports {
					if !slices.Contains(x.Ports, port) {
						x.Ports = append(x.Ports, port)
					}
				}
				x.Since = max(x.Since, p.Env.Uptime/1000)
			}
			// In a cluster PM2 itself holds the port, for all of them.
			for _, f := range d.logs([]pm2Proc{p}) {
				x.LogBytes += f.size()
			}
		}
	}
	for _, u := range unitApps(ctx, ps, ls) {
		p, err := show(ctx, u.Name+".service", "ActiveState", "CanReload", "NRestarts", "ActiveEnterTimestampMonotonic")
		if err != nil {
			continue
		}
		x := wire.RunApp{RunRef: wire.RunRef{Runner: wire.RunnerSystemd, Name: u.Name}, User: u.User, Dir: u.Dir, Start: u.Start, Count: 1, Memory: u.Memory, Ports: u.Ports, Reload: p["CanReload"] == "yes"}
		x.State = map[string]string{"active": "running", "reloading": "running", "failed": "failed", "inactive": "stopped"}[p["ActiveState"]]
		x.State = first(x.State, "starting")
		x.Restarts, _ = strconv.Atoi(p["NRestarts"])
		if us, _ := strconv.ParseInt(p["ActiveEnterTimestampMonotonic"], 10, 64); us > 0 && x.State == "running" {
			x.Since = time.Now().Unix() - (monotonic() - us/1e6)
		}
		for _, f := range unitLogs(ctx, u.Name) {
			x.LogFiles = true
			x.LogBytes += f.size()
		}
		out = append(out, x)
	}
	for i := range out {
		x := &out[i]
		x.Repo, x.Branch = gitOf(x.Dir)
		x.Suggest = suggestUpdate(x.Dir)
	}
	slices.SortFunc(out, func(a, b wire.RunApp) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Runner+a.Home, b.Runner+b.Home))
	})
	return out, nil
}

func pm2State(p pm2Proc) string {
	switch p.Env.Status {
	case "online":
		return "running"
	case "stopped", "stopping":
		return "stopped"
	case "errored":
		return "failed"
	}
	return "starting"
}

func rankState(s string) int {
	return max(0, slices.Index([]string{"failed", "stopped", "starting", "running"}, s))
}

// monotonic is the server's uptime in seconds.
func monotonic() int64 {
	s, _, _ := strings.Cut(readFile("/proc/uptime"), ".")
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// suggestUpdate reads from a folder how people usually update what is in it.
func suggestUpdate(dir string) []string {
	out := []string{}
	if dir == "" || dir == "/" {
		return out
	}
	if exists(filepath.Join(dir, ".git")) {
		out = append(out, "git pull --ff-only")
	}
	pkg := readFile(filepath.Join(dir, "package.json"))
	if pkg == "" {
		return out
	}
	tool := "npm"
	switch {
	case exists(filepath.Join(dir, "pnpm-lock.yaml")):
		tool = "pnpm"
		out = append(out, "pnpm install --frozen-lockfile")
	case exists(filepath.Join(dir, "yarn.lock")):
		tool = "yarn"
		out = append(out, "yarn install --frozen-lockfile")
	case exists(filepath.Join(dir, "package-lock.json")):
		out = append(out, "npm ci")
	default:
		out = append(out, "npm install")
	}
	if regexp.MustCompile(`"build"\s*:`).MatchString(pkg) {
		out = append(out, tool+" run build")
	}
	return out
}

// findRun gives the app back as it is now, so nothing that the agent wouldn't
// list can be named.
func (a *Agent) findRun(ctx context.Context, r wire.RunRef) (*wire.RunApp, *pm2Daemon, error) {
	if err := r.Validate(); err != nil {
		return nil, nil, err
	}
	l, err := a.runApps(ctx)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(l, func(x wire.RunApp) bool { return x.RunRef == r })
	if i < 0 {
		return nil, nil, fmt.Errorf("%s isn't on this server any more", r.Name)
	}
	if r.Runner == wire.RunnerPM2 {
		for _, d := range pm2Daemons(processes()) {
			if d.home == r.Home && d.user == l[i].User {
				return &l[i], &d, nil
			}
		}
		return nil, nil, errors.New("PM2 isn't running any more")
	}
	return &l[i], nil, nil
}

func (d pm2Daemon) named(ctx context.Context, name string) ([]pm2Proc, error) {
	l, err := d.list(ctx)
	return slices.DeleteFunc(l, func(p pm2Proc) bool { return p.Name != name }), err
}

// --- logs

// runLog is a log file, read and emptied as the user it belongs to, so that a
// link in its place leads nowhere that user can't go.
type runLog struct{ path, user string }

func (f runLog) size() int64 {
	if in, err := os.Lstat(f.path); err == nil && in.Mode().IsRegular() {
		return in.Size()
	}
	return 0
}

func (d pm2Daemon) logs(ps []pm2Proc) (out []runLog) {
	for _, p := range ps {
		for _, f := range []string{p.Env.Out, p.Env.Err, p.Env.Both} {
			if filepath.IsAbs(f) && f != "/dev/null" && !slices.ContainsFunc(out, func(x runLog) bool { return x.path == f }) {
				out = append(out, runLog{f, d.user})
			}
		}
	}
	return out
}

// unitLogs are the files a service writes to instead of the journal.
func unitLogs(ctx context.Context, name string) (out []runLog) {
	text, err := run(ctx, "systemctl", "cat", "--no-pager", "--", name+".service")
	if err != nil {
		return nil
	}
	for l := range strings.Lines(text) {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		if k = strings.TrimSpace(k); k != "StandardOutput" && k != "StandardError" {
			continue
		}
		kind, file, _ := strings.Cut(strings.TrimSpace(v), ":")
		if kind != "append" && kind != "file" && kind != "truncate" || !filepath.IsAbs(file) || strings.Contains(file, "%") {
			continue
		}
		in, err := os.Lstat(file)
		if err != nil || !in.Mode().IsRegular() || slices.ContainsFunc(out, func(x runLog) bool { return x.path == file }) {
			continue
		}
		if u, err := user.LookupId(strconv.Itoa(int(in.Sys().(*syscall.Stat_t).Uid))); err == nil {
			out = append(out, runLog{file, u.Username})
		}
	}
	return out
}

func (a *Agent) runLogFiles(ctx context.Context, r wire.RunRef) ([]runLog, error) {
	_, d, err := a.findRun(ctx, r)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return unitLogs(ctx, r.Name), nil
	}
	ps, err := d.named(ctx, r.Name)
	return d.logs(ps), err
}

func (f runLog) as(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "runuser", append([]string{"-u", f.user, "--", name}, append(args, "--", f.path)...)...)
}

// held says that somebody besides the log's owner can put another file or a
// link in its place, such as an app whose folder systemd logs into as root. Then
// the name isn't used a second time: the log is opened once, without following
// a link, and only what is open is read or emptied.
func (f runLog) held() bool {
	u, err := user.Lookup(f.user)
	if err != nil {
		return true
	}
	uid, _ := strconv.Atoi(u.Uid)
	for dir := filepath.Dir(f.path); ; dir = filepath.Dir(dir) {
		in, err := os.Lstat(dir)
		if err != nil {
			return true
		}
		if in.Mode()&os.ModeSymlink == 0 {
			st := in.Sys().(*syscall.Stat_t)
			if o := int(st.Uid); o != 0 && o != uid {
				return true
			}
			open := uint32(0o022)
			if dir == "/var/log" { // the log service's group
				open = 0o002
			}
			if st.Mode&open != 0 && st.Mode&syscall.S_ISVTX == 0 {
				return true
			}
		} else if filepath.Dir(dir) != "/" { // a link such as /data to a disk is fine
			return true
		}
		if dir == "/" {
			return false
		}
	}
}

func (f runLog) open(flags uint64) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, f.path, &unix.OpenHow{Flags: flags | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, plainErr(err)
	}
	h := os.NewFile(uintptr(fd), f.path)
	in, err := h.Stat()
	if err == nil && (!in.Mode().IsRegular() || in.Sys().(*syscall.Stat_t).Nlink != 1) {
		err = errNoFile
	}
	if err == nil {
		// It has to be the owner's still: a file of somebody else is no log of theirs.
		var u *user.User
		if u, err = user.LookupId(strconv.Itoa(int(in.Sys().(*syscall.Stat_t).Uid))); err == nil && u.Username != f.user {
			err = errNoFile
		}
	}
	if err != nil {
		h.Close()
		return nil, err
	}
	return h, nil
}

// reader runs a program that reads the log, given as its last argument.
func (f runLog) reader(ctx context.Context, name string, args ...string) (*exec.Cmd, func(), error) {
	if !f.held() {
		return f.as(ctx, name, args...), func() {}, nil
	}
	h, err := f.open(unix.O_RDONLY)
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, name, append(args, "-")...)
	cmd.Stdin = h
	return cmd, func() { h.Close() }, nil
}

func (f runLog) empty(ctx context.Context) error {
	if f.held() {
		h, err := f.open(unix.O_WRONLY)
		if err != nil {
			return err
		}
		defer h.Close()
		return h.Truncate(0)
	}
	if out, err := f.as(ctx, "truncate", "-c", "-s", "0").CombinedOutput(); err != nil {
		return errors.New(first(strings.TrimSpace(string(out)), err.Error()))
	}
	return nil
}

func (a *Agent) runLogs(ctx context.Context, r wire.RunRef, emit func(any) error) error {
	fs, err := a.runLogFiles(ctx, r)
	if err != nil {
		return err
	}
	line := func(l string) { _ = emit(wire.LogLine{Line: l}) }
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, f := range fs {
		wg.Go(func() {
			follow := "-F"
			if f.held() { // by what is open, as the name can't be trusted
				follow = "-f"
			}
			cmd, done, err := f.reader(ctx, "tail", "-q", "-n", strconv.Itoa(max(50, 300/len(fs))), follow)
			if err != nil {
				return
			}
			defer done()
			// Not an error when it ends: the other files may still have something.
			_ = streamCmd(ctx, func(l string) {
				mu.Lock()
				defer mu.Unlock()
				line(l)
			}, cmd)
		})
	}
	wg.Wait()
	if len(fs) > 0 || r.Runner == wire.RunnerPM2 {
		return ctx.Err()
	}
	return stream(ctx, line, "journalctl", "--no-pager", "-o", "short-iso", "--no-hostname", "-n", "300", "-f", "-u", r.Name+".service")
}

const journalMost = 500_000 // lines in a download

func (a *Agent) runLogZip(ctx context.Context, r wire.RunRef, w io.Writer) error {
	fs, err := a.runLogFiles(ctx, r)
	if err != nil {
		return err
	}
	z := zip.NewWriter(w)
	add := func(name string, cmd *exec.Cmd) error {
		e, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
		if err != nil {
			return err
		}
		cmd.Stdout = e
		return cmd.Run()
	}
	used := map[string]int{}
	for _, f := range fs {
		if f.size() == 0 {
			continue
		}
		name := filepath.Base(f.path)
		if used[name]++; used[name] > 1 {
			name = strconv.Itoa(used[name]) + "-" + name
		}
		cmd, done, err := f.reader(ctx, "cat")
		if err != nil {
			return fmt.Errorf("can't read %s: %w", f.path, err)
		}
		err = add(name, cmd)
		done()
		if err != nil {
			return fmt.Errorf("can't read %s: %w", f.path, err)
		}
	}
	if len(fs) == 0 && r.Runner == wire.RunnerSystemd {
		if err := add(r.Name+".log", exec.CommandContext(ctx, "journalctl", "--no-pager", "-o", "short-iso", "--no-hostname", "-n", strconv.Itoa(journalMost), "-u", r.Name+".service")); err != nil {
			return err
		}
	}
	return z.Close()
}

func (a *Agent) runLogEmpty(ctx context.Context, r wire.RunRef) error {
	fs, err := a.runLogFiles(ctx, r)
	if err != nil {
		return err
	}
	if len(fs) == 0 {
		return errors.New("its log is in the server's journal, which is one for all services and clears old lines itself")
	}
	for _, f := range fs {
		if f.size() == 0 {
			continue
		}
		if err := f.empty(ctx); err != nil {
			return err
		}
	}
	return nil
}

// --- changes

func (a *Agent) runAction(ctx context.Context, r wire.RunAction) error {
	unlock, err := a.lock("run/" + r.Runner + r.Home + "/" + r.Name)
	if err != nil {
		return err
	}
	defer unlock()
	return a.runDo(ctx, r)
}

func (a *Agent) runDo(ctx context.Context, r wire.RunAction) error {
	if !slices.Contains([]string{"start", "stop", "restart", "reload"}, r.Action) {
		return errors.New("pick start, stop, restart or reload")
	}
	x, d, err := a.findRun(ctx, r.RunRef)
	if err != nil {
		return err
	}
	if r.Action == "reload" && !x.Reload {
		if d != nil {
			return errors.New("only an app in PM2's cluster mode can reload. Restart it instead")
		}
		return errors.New("this service has no way to reload. Restart it instead")
	}
	if d == nil {
		if _, err := run(ctx, "systemctl", r.Action, "--", r.Name+".service"); err != nil {
			return err
		}
	} else {
		ps, err := d.named(ctx, r.Name)
		if err != nil {
			return err
		}
		for _, p := range ps { // one after the other, so that a cluster keeps answering
			switch r.Action {
			case "stop":
				err = d.call(ctx, "stopProcessId", p.PMID, nil)
			case "start":
				if p.Env.Status == "online" || p.Env.Status == "launching" {
					continue
				}
				err = d.call(ctx, "restartProcessId", map[string]int{"id": p.PMID}, nil)
			case "restart":
				err = d.call(ctx, "restartProcessId", map[string]int{"id": p.PMID}, nil)
			case "reload":
				err = d.call(ctx, "reloadProcessId", map[string]int{"id": p.PMID}, nil)
			}
			if err != nil {
				return err
			}
		}
	}
	if r.Action == "stop" {
		return nil
	}
	return a.staysUp(ctx, r.RunRef, "", 5)
}

// staysUp waits until an app has run for a few seconds without a restart and,
// with an address, answers there.
func (a *Agent) staysUp(ctx context.Context, r wire.RunRef, health string, secs int) error {
	const calm = 3 * time.Second
	end := time.Now().Add(time.Duration(secs) * time.Second)
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	restarts, since, last := -1, time.Now(), ""
	for {
		x, _, err := a.findRun(ctx, r)
		if err != nil {
			return err
		}
		if x.State != "running" || x.Restarts != restarts {
			if restarts >= 0 && x.Restarts != restarts {
				last = "it keeps crashing. Its log says why"
			} else if x.State != "running" {
				last = "it is " + x.State + ". Its log says why"
			}
			restarts, since = x.Restarts, time.Now()
		}
		if x.State == "failed" {
			return errors.New(r.Name + " doesn't start: " + last)
		}
		if x.State == "running" && time.Since(since) >= calm {
			if health == "" {
				return nil
			}
			res, err := client.Get(health)
			if err == nil {
				res.Body.Close()
				if res.StatusCode < 400 {
					return nil
				}
				last = health + " answers " + res.Status
			} else {
				last = health + " doesn't answer"
			}
		}
		if time.Now().After(end) && time.Since(since) >= min(calm, time.Duration(secs)*time.Second) || time.Now().After(end.Add(20*time.Second)) {
			return errors.New(r.Name + " isn't well: " + first(last, "it doesn't stay up"))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

var (
	envName      = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	notForBuilds = regexp.MustCompile(`^(NODE_ENV|NODE_OPTIONS|NODE_APP_INSTANCE|NODE_CHANNEL_.*|NODE_UNIQUE_ID|HOME|USER|LOGNAME|SHELL|PWD|OLDPWD|MAIL|TERM|PATH|INVOCATION_ID|JOURNAL_STREAM|SYSTEMD_.*|NOTIFY_SOCKET|LISTEN_.*|MAINPID|SSH_.*|SUDO_.*|XDG_.*|PM2_.*|LD_.*|BASH_.*|GIT_.*)$`)
)

// buildEnv is what the commands of an update see: the app's own Node.js first,
// and the variables it runs with. Both only when the app's user may as well be
// the folder's owner, who runs the commands.
func buildEnv(pid, uid int, name, home string) []string {
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	var env []string
	dir := "/proc/" + strconv.Itoa(pid)
	if in, err := os.Stat(dir); pid > 0 && err == nil {
		if exe, err := os.Readlink(dir + "/exe"); err == nil && filepath.Base(exe) == "node" {
			bin := filepath.Dir(exe)
			if o, _, _, _ := ownerOf(bin); o == 0 || o == uid {
				path = bin + ":" + path
			}
		}
		if int(in.Sys().(*syscall.Stat_t).Uid) == uid {
			for kv := range strings.SplitSeq(readFile(dir+"/environ"), "\x00") {
				k, v, ok := strings.Cut(kv, "=")
				if ok && k == "PATH" {
					path += ":" + v
				} else if ok && envName.MatchString(k) && !notForBuilds.MatchString(k) {
					env = append(env, kv)
				}
			}
		}
	}
	return append(env, "PATH="+path, "HOME="+home, "USER="+name, "LOGNAME="+name, "CI=1", "NPM_CONFIG_INCLUDE=dev", "NPM_CONFIG_UPDATE_NOTIFIER=false", "GIT_TERMINAL_PROMPT=0")
}

func (a *Agent) runUpdate(ctx context.Context, u wire.RunUpdate, emit func(any) error) error {
	s := u.Spec
	if err := s.Validate(); err != nil {
		return err
	}
	unlock, err := a.lock("run/" + u.Runner + u.Home + "/" + u.Name)
	if err != nil {
		return err
	}
	defer unlock()
	_, d, err := a.findRun(ctx, u.RunRef)
	if err != nil {
		return err
	}
	if in, err := os.Stat(s.Dir); err != nil || !in.IsDir() {
		return fmt.Errorf("the folder %s isn't there", s.Dir)
	}
	pid := 0
	if d != nil {
		if ps, _ := d.named(ctx, u.Name); len(ps) > 0 {
			pid = ps[0].PID
		}
	} else if p, err := show(ctx, u.Name+".service", "MainPID"); err == nil {
		pid, _ = strconv.Atoi(p["MainPID"])
	}
	uid, _, name, home := ownerOf(s.Dir)
	env := buildEnv(pid, uid, name, home)
	command := func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", name, "--"}, args...)...)
		cmd.Dir, cmd.Env = s.Dir, env
		return cmd
	}
	commit := func(ctx context.Context) string {
		out, err := command(ctx, "git", "rev-parse", "HEAD").Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	all := func(ctx context.Context, cmds []string) error {
		for _, c := range cmds {
			if err := timed(emit, c, func(line func(string)) error {
				return said(ctx, line, command(ctx, "bash", "-o", "pipefail", "-c", c))
			}); err != nil {
				return err
			}
		}
		if s.After != "" {
			title := map[string]string{"restart": "Restart", "reload": "Reload"}[s.After]
			if err := timed(emit, title, func(func(string)) error {
				return a.runDo(ctx, wire.RunAction{RunRef: u.RunRef, Action: s.After})
			}); err != nil {
				return err
			}
		}
		return timed(emit, "Check that it runs", func(func(string)) error { return a.staysUp(ctx, u.RunRef, s.Health, s.HealthSecs) })
	}

	before := commit(ctx)
	err = all(ctx, s.Commands)
	if err == nil {
		return nil
	}
	back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
	defer cancel()
	now := commit(back)
	if before == "" || now == "" || now == before {
		return err
	}
	// --keep stops rather than lose a change that somebody made on the server.
	if e := timed(emit, "Go back to "+before[:min(8, len(before))], func(line func(string)) error {
		return said(back, line, command(back, "git", "reset", "--keep", before))
	}); e != nil {
		return fmt.Errorf("%w. Going back failed too: %w", err, e)
	}
	rest := slices.DeleteFunc(slices.Clone(s.Commands), func(c string) bool { return strings.HasPrefix(strings.TrimSpace(c), "git ") })
	if e := all(back, rest); e != nil {
		return fmt.Errorf("%w. The code from before is back, but: %w", err, e)
	}
	return fmt.Errorf("%w. The version from before runs again", err)
}
