package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func (a *Agent) dockerState(project string) string {
	return filepath.Join(a.StateDir, "docker", project)
}

func (a *Agent) dockerHistory(project string) []wire.DockerRelease {
	l := []wire.DockerRelease{}
	_ = json.Unmarshal([]byte(readFile(filepath.Join(a.dockerState(project), "history.json"))), &l)
	return l
}

func (a *Agent) addDockerHistory(project string, r wire.DockerRelease) error {
	l := append(a.dockerHistory(project), r)
	b, _ := json.Marshal(l[max(0, len(l)-30):])
	return writeAtomic(filepath.Join(a.dockerState(project), "history.json"), b, 0o600, 0, 0)
}

// dockerBegin is the start of every change to a Docker app.
func (a *Agent) dockerBegin(s wire.DockerSpec) (func(), error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	for _, f := range s.Files {
		if !exists(f) {
			return nil, fmt.Errorf("its compose file %s isn't there any more", f)
		}
	}
	unlock, err := a.lock("docker/" + s.Project)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(a.dockerState(s.Project), 0o700); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func merge(vars []wire.EnvVar, more map[string]string) []wire.EnvVar {
	out := slices.Clone(vars)
	for k, v := range more {
		if i := slices.IndexFunc(out, func(e wire.EnvVar) bool { return e.Key == k }); i >= 0 {
			out[i].Value = v
		} else {
			out = append(out, wire.EnvVar{Key: k, Value: v})
		}
	}
	return out
}

func value(vars []wire.EnvVar, key string) string {
	for _, v := range vars {
		if v.Key == key {
			return v.Value
		}
	}
	return ""
}

// Compare the registry and other image variables as well as the tag.
// A migration between registries can reuse the same commit.
func sameVars(a, b []wire.EnvVar) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(v wire.EnvVar) bool { return !slices.Contains(b, v) })
}

// nowRunning says which variables bring up what runs at the moment.
func nowRunning(ctx context.Context, s wire.DockerSpec) (vars []wire.EnvVar, in []inspected, err error) {
	l, err := containers(ctx, s.Project)
	if err != nil {
		return nil, nil, err
	}
	if in, err = inspect(ctx, l); err != nil {
		return nil, nil, err
	}
	f, err := readCompose(ctx, s.DockerRef)
	if err != nil {
		return nil, nil, err
	}
	got, _, _, err := activeRelease(ctx, s, f, in)
	if err != nil {
		return nil, nil, err
	}
	for k := range got { // only what the settings are about; .env decides the rest
		if k != s.VersionVar && value(s.Vars, k) == "" {
			delete(got, k)
		}
	}
	return merge(s.Vars, got), in, nil
}

// setVersion keeps the version in .env up to date where it is written there, so
// that docker compose typed by hand starts the same version.
func setVersion(s wire.DockerSpec, version string) error {
	if s.VersionVar == "" {
		return nil
	}
	text := readFile(s.EnvFile())
	vars, at := parseDotenv(text)
	if i, ok := at[s.VersionVar]; !ok || vars[i].Value == version {
		return nil
	}
	return replaceFile(s.EnvFile(), editDotenv(text, []wire.EnvVar{{Key: s.VersionVar, Value: version}}, nil))
}

// replaceFile keeps the owner and mode a file has.
func replaceFile(file, text string) error {
	uid, gid, mode := 0, 0, os.FileMode(0o600)
	if in, err := os.Stat(file); err == nil {
		uid, gid, _, _ = ownerOf(file)
		mode = in.Mode().Perm()
	}
	return writeAtomic(file, []byte(text), mode, uid, gid)
}

func (a *Agent) dockerDeploy(ctx context.Context, d wire.DockerDeploy, emit func(any) error) (*wire.DockerRelease, error) {
	s := d.Spec
	unlock, err := a.dockerBegin(s)
	if err != nil {
		return nil, err
	}
	defer unlock()
	old, was, err := nowRunning(ctx, s)
	if err != nil {
		return nil, err
	}
	rel := wire.DockerRelease{Version: d.Version, Vars: s.Vars, At: time.Now().Unix()}
	if d.Back == wire.DockerBefore {
		if s.Back == "" {
			return nil, errors.New("the app has no script for going back")
		}
		rel.Version = ""
	} else if d.Back != 0 {
		h := a.dockerHistory(s.Project)
		i := slices.IndexFunc(h, func(r wire.DockerRelease) bool { return r.At == d.Back })
		if i < 0 || h[i].Version == "" {
			return nil, errors.New("that version isn't in the list any more")
		}
		rel.Version, rel.Vars = h[i].Version, h[i].Vars
	}
	if s.VersionVar != "" && d.Back != wire.DockerBefore && !wire.ValidImageTag(rel.Version) {
		return nil, errors.New("a version has letters, digits, dots and dashes, such as 1.4.2")
	}
	oldVersion := value(old, s.VersionVar)
	h := a.dockerHistory(s.Project)
	prior := slices.DeleteFunc(slices.Clone(old), func(v wire.EnvVar) bool { return v.Key == s.VersionVar })
	if oldVersion != "" && (len(h) == 0 || h[len(h)-1].Version != oldVersion || !sameVars(h[len(h)-1].Vars, prior)) {
		// A failed first attempt can leave broken containers. They must not
		// get into the list of versions to go back to. If this deploy fails,
		// they still come back: a service may only have been stopped.
		if err := verifyContainers(ctx, s, old, nil, func(string) {}, false); err != nil {
			a.Log.Info("not kept as a version to go back to", "docker", s.Project, "version", oldVersion, "err", err)
		} else if err := a.addDockerHistory(s.Project, wire.DockerRelease{Version: oldVersion, Vars: prior, At: rel.At - 1, Seen: true}); err != nil {
			return nil, err
		}
	}
	if s.Script != "" {
		err = a.dockerScript(ctx, s, &rel, old, was, emit)
	} else {
		err = a.dockerSwitch(ctx, s, rel, d.Back != 0, old, was, emit)
	}
	if err != nil {
		return nil, err
	}
	// A cut-off deploy that couldn't be undone is over once another one works.
	os.Remove(a.markFile(s.Project))
	return &rel, a.addDockerHistory(s.Project, rel)
}

// An unsuccessful script may have rolled back already. Only try the back
// script when a successful deployment fails the independent checks.
func (a *Agent) dockerScript(ctx context.Context, s wire.DockerSpec, rel *wire.DockerRelease, old []wire.EnvVar, was []inspected, emit func(any) error) error {
	before := value(old, s.VersionVar)
	back := rel.Version == ""
	script, args := s.Script, []string{rel.Version}
	if back {
		script, args = s.Back, nil
	}
	if err := runDockerScript(ctx, s, script, args, rel.Vars, emit); err != nil {
		return err
	}
	if back {
		now, _, err := nowRunning(ctx, s)
		if err != nil {
			return err
		}
		v := value(now, s.VersionVar)
		if v == "" || sameVars(now, old) {
			return errors.New("the rollback script did not switch to a single different version")
		}
		rel.Version, rel.Vars = v, slices.DeleteFunc(now, func(e wire.EnvVar) bool { return e.Key == s.VersionVar })
	}
	err := verifyScript(ctx, s, *rel, was, emit)
	if err == nil || back || s.Back == "" || before == "" {
		return err
	}

	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(s.HealthSecs)*time.Second+5*time.Minute)
	defer cancel()
	now, _, readErr := nowRunning(recovery, s)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if sameVars(now, old) {
		return err
	}
	prior := slices.DeleteFunc(slices.Clone(old), func(v wire.EnvVar) bool { return v.Key == s.VersionVar })
	if e := runDockerScript(recovery, s, s.Back, nil, prior, emit); e != nil {
		return fmt.Errorf("%w. Rollback failed: %w", err, e)
	}
	if e := verifyScript(recovery, s, wire.DockerRelease{Version: before, Vars: prior}, was, emit); e != nil {
		return fmt.Errorf("%w. Rollback verification failed: %w", err, e)
	}
	return fmt.Errorf("%w. Version %s runs again", err, before)
}

func verifyScript(ctx context.Context, s wire.DockerSpec, rel wire.DockerRelease, was []inspected, emit func(any) error) error {
	return timed(emit, "Check the release", func(line func(string)) error {
		vars := merge(rel.Vars, map[string]string{s.VersionVar: rel.Version})
		if err := dockerHealthy(ctx, s, vars, was, line); err != nil {
			return err
		}
		line("Version " + rel.Version + " runs")
		return nil
	})
}

func runDockerScript(ctx context.Context, s wire.DockerSpec, script string, args []string, vars []wire.EnvVar, emit func(any) error) error {
	file := filepath.Join(s.Dir, script)
	if real, err := filepath.EvalSymlinks(file); err != nil {
		return fmt.Errorf("%s isn't in the app's folder", script)
	} else if dir, err := filepath.EvalSymlinks(s.Dir); err != nil || !inside(dir, real) {
		return fmt.Errorf("%s leads out of the app's folder", script)
	}
	return timed(emit, "Run "+script, func(line func(string)) error {
		_, _, name, home := ownerOf(file)
		cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", name, "--", "bash", file}, args...)...)
		cmd.Dir = s.Dir
		cmd.Env = append(os.Environ(), "HOME="+home, "USER="+name, "LOGNAME="+name)
		for _, v := range vars {
			cmd.Env = append(cmd.Env, v.Key+"="+v.Value)
		}
		return said(ctx, line, cmd)
	})
}

// dockerMark is kept while containers are being replaced, for a restart of the agent
// in the middle of it.
type dockerMark struct {
	Spec wire.DockerSpec `json:"spec"`
	Old  []wire.EnvVar   `json:"old"`
	New  []wire.EnvVar   `json:"new"`
	// Left has the containers there were when going back failed. One that was
	// made later is somebody else's work.
	Left []string `json:"left,omitempty"`
}

func (a *Agent) markFile(project string) string {
	return filepath.Join(a.dockerState(project), "deploying")
}

// keepMark leaves a failed way back for the next start of the agent.
func (a *Agent) keepMark(ctx context.Context, d dockerMark) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	l, err := containers(ctx, d.Spec.Project)
	if err != nil {
		return err
	}
	d.Left = nil
	for _, c := range l {
		d.Left = append(d.Left, c.ID)
	}
	b, _ := json.Marshal(d)
	return writeAtomic(a.markFile(d.Spec.Project), b, 0o600, 0, 0)
}

func (a *Agent) dockerSwitch(ctx context.Context, s wire.DockerSpec, rel wire.DockerRelease, back bool, old []wire.EnvVar, was []inspected, emit func(any) error) error {
	vars := rel.Vars
	if s.VersionVar != "" {
		vars = merge(vars, map[string]string{s.VersionVar: rel.Version})
	}
	pull, change, err := releaseTargets(ctx, s, vars, was)
	if err != nil {
		return err
	}
	if err := timed(emit, "Pull images", func(line func(string)) error {
		args := append([]string{"pull", "--quiet", "--ignore-buildable"}, pull...)
		if err := said(ctx, line, compose(ctx, s.DockerRef, vars, args...)); err != nil {
			return err
		}
		if s.Migrate != "" && !back { // it is usually behind a profile, so named on its own
			return said(ctx, line, compose(ctx, s.DockerRef, vars, "pull", "--quiet", s.Migrate))
		}
		return nil
	}); err != nil {
		return err
	}
	if s.Migrate != "" && !back {
		if err := timed(emit, "Migrate", func(line func(string)) error {
			args := []string{"run", "--rm", "-T"}
			if len(change) > 0 {
				args = append(args, "--no-deps")
			}
			return said(ctx, line, compose(ctx, s.DockerRef, vars, append(args, s.Migrate)...))
		}); err != nil {
			return fmt.Errorf("%w. Nothing was restarted", err)
		}
	}
	mark, d := a.markFile(s.Project), dockerMark{Spec: s, Old: old, New: vars}
	b, _ := json.Marshal(d)
	if err := writeAtomic(mark, b, 0o600, 0, 0); err != nil {
		return err
	}
	err = setVersion(s, rel.Version)
	if err == nil {
		err = a.dockerUp(ctx, s, vars, was, emit, "Restart", change...)
	}
	if err == nil {
		return nil
	}
	if len(was) == 0 || (s.VersionVar != "" && value(old, s.VersionVar) == "") {
		os.Remove(mark) // No prior release to retry.
		return err
	}
	// Whatever went wrong, also a cancelled job, what ran before comes back.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(s.HealthSecs)*time.Second+5*time.Minute)
	defer cancel()
	if e := a.dockerGoBack(ctx, s, old, was, emit); e != nil {
		return fmt.Errorf("%w. Going back didn't work either: %w", err, errors.Join(e, a.keepMark(ctx, d)))
	}
	if v := value(old, s.VersionVar); v != "" {
		return fmt.Errorf("%w. Version %s runs again", err, v)
	}
	return fmt.Errorf("%w. The images from before run again", err)
}

func (a *Agent) dockerGoBack(ctx context.Context, s wire.DockerSpec, old []wire.EnvVar, was []inspected, emit func(any) error) error {
	if s.VersionVar != "" && value(old, s.VersionVar) == "" {
		return errors.New("the previous containers had no single version to restore")
	}
	// On restart only the release variables survived. Use the containers we
	// see now to check dependencies, never to retag the previous images.
	current := was
	if was == nil && s.VersionVar != "" {
		list, err := containers(ctx, s.Project)
		if err != nil {
			return err
		}
		current, err = inspect(ctx, list)
		if err != nil {
			return err
		}
	}
	pull, change, err := releaseTargets(ctx, s, old, current)
	if err != nil {
		return err
	}
	for _, c := range was { // a name such as app:latest means the new image by now
		if len(pull) > 0 && !slices.Contains(pull, c.Config.Labels[serviceKey]) {
			continue
		}
		if ref := c.Config.Image; ref != "" && !strings.Contains(ref, "@") && !strings.HasPrefix(ref, "sha256:") {
			_, _ = run(ctx, "docker", "tag", c.Image, ref)
		}
	}
	if v := value(old, s.VersionVar); v != "" {
		if err := setVersion(s, v); err != nil {
			return err
		}
	}
	return a.dockerUp(ctx, s, old, was, emit, "Go back", change...)
}

// dockerUp brings the app to what its files and vars say, and waits until it
// answers. An app that is healthy again has nothing left to recover from.
func (a *Agent) dockerUp(ctx context.Context, s wire.DockerSpec, vars []wire.EnvVar, was []inspected, emit func(any) error, step string, change ...string) error {
	if err := timed(emit, step, func(line func(string)) error {
		args := []string{"up", "--detach", "--no-build", "--pull", "missing"}
		if len(change) > 0 {
			args = append(append(args, "--no-deps"), change...)
		}
		return said(ctx, line, compose(ctx, s.DockerRef, vars, args...))
	}); err != nil {
		return err
	}
	if err := timed(emit, "Health check", func(line func(string)) error { return dockerHealthy(ctx, s, vars, was, line) }); err != nil {
		return err
	}
	os.Remove(a.markFile(s.Project))
	return nil
}

// deployedSince says whether somebody else has dealt with a deploy that was cut
// off: another version runs, or the new one does and is healthy.
func deployedSince(ctx context.Context, d dockerMark) (bool, error) {
	s := d.Spec
	if len(d.Left) > 0 {
		l, err := containers(ctx, s.Project)
		if err != nil {
			return false, err
		}
		if !slices.ContainsFunc(l, func(c container) bool { return c.State != "exited" && c.State != "created" }) {
			return false, errors.New("the app was stopped, so it stays that way")
		}
	}
	if s.VersionVar == "" || len(d.New) == 0 {
		return false, nil
	}
	before, err := deploymentServices(ctx, s, d.Old)
	if err != nil {
		return false, err
	}
	after, err := deploymentServices(ctx, s, d.New)
	if err != nil {
		return false, err
	}
	now, in, err := nowRunning(ctx, s)
	if err != nil {
		return false, err
	}
	other, all := false, true
	for _, c := range in {
		name, image := c.Config.Labels[serviceKey], c.Config.Image
		if !after[name].versioned || after[name].job {
			continue
		}
		theirs := len(d.Left) > 0 && !slices.Contains(d.Left, c.ID)
		other = other || image != before[name].image && (theirs || image != after[name].image)
		all = all && image == after[name].image
	}
	if other {
		// Do not undo an operator's work, or forget the old release while
		// the replacement is incomplete. A single new image proves neither.
		if value(now, s.VersionVar) == "" {
			return false, errors.New("the containers disagree on the replacement version")
		}
		if err := verifyContainers(ctx, s, now, nil, func(string) {}, false); err != nil {
			return false, fmt.Errorf("cannot confirm the replacement release: %w", err)
		}
	} else if !all || sameVars(d.Old, d.New) || dockerHealthy(ctx, s, d.New, nil, func(string) {}) != nil {
		return false, nil
	}
	// The cut-off deploy may have left its own version in .env.
	env, _ := parseDotenv(readFile(s.EnvFile()))
	if v := value(now, s.VersionVar); v != "" && value(env, s.VersionVar) == value(d.New, s.VersionVar) {
		return true, setVersion(s, v)
	}
	return true, nil
}

// recoverDocker finishes going back where a restart of the agent cut in.
func (a *Agent) recoverDocker(ctx context.Context) {
	marks, _ := filepath.Glob(filepath.Join(a.StateDir, "docker", "*", "deploying"))
	for _, m := range marks {
		project := filepath.Base(filepath.Dir(m))
		unlock, err := a.lock("docker/" + project)
		if err != nil {
			continue
		}
		var d dockerMark
		if json.Unmarshal([]byte(readFile(m)), &d) == nil && d.Spec.Project == project && d.Spec.Validate() == nil {
			a.Log.Warn("a deploy was cut off", "docker", d.Spec.Project)
			if v := value(d.Old, d.Spec.VersionVar); v != "" || d.Spec.VersionVar == "" {
				var over bool
				if over, err = deployedSince(ctx, d); err == nil && !over {
					if err = a.dockerGoBack(ctx, d.Spec, d.Old, nil, func(any) error { return nil }); err != nil {
						err = errors.Join(err, a.keepMark(ctx, d))
					}
				}
				if over {
					a.Log.Info("a newer deploy is live, so nothing goes back", "docker", d.Spec.Project)
				}
				if err != nil {
					a.Log.Error("recover", "docker", d.Spec.Project, "err", err)
				}
			}
		}
		// Docker can start later than the agent. A failed recovery needs
		// the same marker when the agent next starts.
		if err == nil {
			os.Remove(m)
		}
		unlock()
	}
}

// --- env vars and the compose file

func (a *Agent) envSaves(project string) []int64 {
	out := []int64{}
	m, _ := filepath.Glob(filepath.Join(a.dockerState(project), "env-*"))
	for _, f := range m {
		if n, err := strconv.ParseInt(strings.TrimPrefix(filepath.Base(f), "env-"), 10, 64); err == nil {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b int64) int { return int(b - a) })
	return out
}

func (a *Agent) dockerEnv(ctx context.Context, r wire.DockerRef) (*wire.DockerEnv, error) {
	r, err := locate(ctx, r)
	if err != nil {
		return nil, err
	}
	text := readFile(r.EnvFile())
	vars, _ := parseDotenv(text)
	return &wire.DockerEnv{Vars: vars, Text: text, Sum: sum([]byte(text)), Saves: a.envSaves(r.Project)}, nil
}

var errChanged = errors.New("the file was changed on the server in the meantime; load it again first")

func (a *Agent) dockerEnvSave(ctx context.Context, r wire.DockerEnvSave, emit func(any) error) error {
	s := r.Spec
	for _, v := range r.Set {
		if !wire.ValidEnvKey(v.Key) || strings.Contains(v.Value, "\x00") {
			return fmt.Errorf("%q isn't a valid variable name", v.Key)
		}
	}
	unlock, err := a.dockerBegin(s)
	if err != nil {
		return err
	}
	defer unlock()
	old := readFile(s.EnvFile())
	if sum([]byte(old)) != r.IfSum {
		return errChanged
	}
	text := editDotenv(old, r.Set, r.Unset)
	if r.Undo != 0 {
		b, err := os.ReadFile(filepath.Join(a.dockerState(s.Project), fmt.Sprintf("env-%d", r.Undo)))
		if err != nil {
			return errors.New("that earlier version isn't kept any more")
		}
		text = string(b)
	} else if r.Text != "" {
		text = r.Text
	}
	if r.Undo != 0 || r.Text != "" {
		text = keepVersion(text, old, s.VersionVar)
	}
	if text == old {
		return nil
	}
	// Read before anything changes: it is how to come back.
	vars, was, err := nowRunning(ctx, s)
	if err != nil {
		return err
	}
	if err := timed(emit, "Save", func(line func(string)) error {
		return a.changeFile(ctx, s, s.EnvFile(), "env", old, text, vars)
	}); err != nil || !r.Apply || len(was) == 0 {
		return err
	}
	return a.applyOrUndo(ctx, s, s.EnvFile(), old, vars, was, emit)
}

// keepVersion makes an earlier .env name the version that runs now. Only a
// deploy changes that one.
func keepVersion(text, old, name string) string {
	if name == "" {
		return text
	}
	then, thenAt := parseDotenv(text)
	now, nowAt := parseDotenv(old)
	i, was := thenAt[name]
	j, is := nowAt[name]
	switch {
	case !is && was:
		return editDotenv(text, nil, []string{name})
	case is && (!was || then[i].Value != now[j].Value):
		return editDotenv(text, []wire.EnvVar{now[j]}, nil)
	}
	return text
}

// changeFile replaces .env or the compose file, keeps the old one, and makes
// sure Compose can read the result.
func (a *Agent) changeFile(ctx context.Context, s wire.DockerSpec, file, kind, old, text string, vars []wire.EnvVar) error {
	dir := a.dockerState(s.Project)
	if err := writeAtomic(filepath.Join(dir, fmt.Sprintf("%s-%d", kind, time.Now().Unix())), []byte(old), 0o600, 0, 0); err != nil {
		return err
	}
	kept, _ := filepath.Glob(filepath.Join(dir, kind+"-*"))
	slices.Sort(kept)
	for _, f := range kept[:max(0, len(kept)-dockerSaves)] {
		os.Remove(f)
	}
	if err := replaceFile(file, text); err != nil {
		return err
	}
	if s.VersionVar != "" && value(vars, s.VersionVar) == "" { // nothing ran yet, and any version will do to check
		vars = merge(vars, map[string]string{s.VersionVar: "check"})
	}
	if err := said(ctx, func(string) {}, compose(ctx, s.DockerRef, vars, "config", "--quiet")); err != nil {
		return errors.Join(fmt.Errorf("Compose can't use this, so the file is as it was: %w", err), replaceFile(file, old))
	}
	return nil
}

func (a *Agent) applyOrUndo(ctx context.Context, s wire.DockerSpec, file, old string, vars []wire.EnvVar, was []inspected, emit func(any) error) error {
	err := a.dockerUp(ctx, s, vars, was, emit, "Restart what changed")
	if err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(s.HealthSecs)*time.Second+5*time.Minute)
	defer cancel()
	if e := errors.Join(replaceFile(file, old), a.dockerUp(ctx, s, vars, was, emit, "Go back")); e != nil {
		return fmt.Errorf("%w. Going back didn't work either: %w", err, e)
	}
	return fmt.Errorf("%w. The change was taken back, and what ran before runs again", err)
}

const maxCompose = 256 << 10

func (a *Agent) dockerFile(ctx context.Context, r wire.DockerRef) (*wire.DockerFile, error) {
	r, err := locate(ctx, r)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(r.Files[0])
	if err != nil {
		return nil, err
	}
	if len(b) > maxCompose {
		return nil, errors.New("the compose file is too large to show")
	}
	return &wire.DockerFile{Path: r.Files[0], Text: string(b), Sum: sum(b)}, nil
}

func (a *Agent) dockerFileSave(ctx context.Context, r wire.DockerFileSave, emit func(any) error) error {
	s := r.Spec
	if len(r.Text) > maxCompose || strings.TrimSpace(r.Text) == "" {
		return errors.New("the compose file is empty or too large")
	}
	unlock, err := a.dockerBegin(s)
	if err != nil {
		return err
	}
	defer unlock()
	file := s.Files[0]
	old := readFile(file)
	if sum([]byte(old)) != r.IfSum {
		return errChanged
	}
	vars, was, err := nowRunning(ctx, s)
	if err != nil {
		return err
	}
	if err := timed(emit, "Save", func(line func(string)) error {
		return a.changeFile(ctx, s, file, "compose", old, r.Text, vars)
	}); err != nil || len(was) == 0 {
		return err
	}
	return a.applyOrUndo(ctx, s, file, old, vars, was, emit)
}

// --- new apps

func (a *Agent) dockerCreate(ctx context.Context, r wire.DockerCreate) (*wire.DockerInfo, error) {
	ref := wire.DockerRef{Project: r.Project, Dir: filepath.Join(dockerDir, r.Project)}
	ref.Files = []string{filepath.Join(ref.Dir, "compose.yml")}
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	if len(r.Compose) > maxCompose || len(r.Env) > maxCompose || strings.TrimSpace(r.Compose) == "" {
		return nil, errors.New("the compose file is empty or too large")
	}
	unlock, err := a.lock("docker/" + r.Project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !hasCompose(ctx) {
		return nil, errors.New("Docker with Compose isn't installed on this server")
	}
	l, err := containers(ctx, r.Project)
	if err != nil {
		return nil, err
	}
	vols, err := volumes(ctx, r.Project)
	if err != nil {
		return nil, err
	}
	switch {
	case len(l) > 0 || exists(ref.Dir):
		return nil, fmt.Errorf("a Docker app named %s is already on this server", r.Project)
	case len(vols) > 0:
		return nil, fmt.Errorf("volumes of an earlier %s are still on this server, and a new app would take them over; pick another name, or remove them there with docker volume rm", r.Project)
	}
	if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
		return nil, err
	}
	info, err := func() (*wire.DockerInfo, error) {
		if err := errors.Join(os.WriteFile(ref.Files[0], []byte(r.Compose), 0o600), os.WriteFile(ref.EnvFile(), []byte(r.Env), 0o600)); err != nil {
			return nil, err
		}
		f, err := readCompose(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("Compose can't read this file: %w", err)
		}
		for n, s := range f.Services {
			if s.Image == "" {
				return nil, fmt.Errorf("the service %s has no image; images aren't built on the server, so name one from a registry", n)
			}
		}
		return a.dockerInfoNew(ref, f), nil
	}()
	if err != nil {
		os.RemoveAll(ref.Dir)
	}
	return info, err
}

func (a *Agent) dockerInfoNew(ref wire.DockerRef, f *composeFile) *wire.DockerInfo {
	_, tag := running(f, nil)
	s := wire.DockerSpec{DockerRef: ref, VersionVar: tag, Vars: []wire.EnvVar{}, HealthSecs: 90}
	for n := range f.Services {
		if n == "migrate" || n == "migrations" || n == "migration" {
			s.Migrate = n
		}
	}
	vars, _ := parseDotenv(readFile(ref.EnvFile()))
	return &wire.DockerInfo{Suggest: s, Version: value(vars, tag)}
}

// dockerRemove stops an app that was made in the panel. Its folder goes to the
// trash, and its volumes stay in Docker.
func (a *Agent) dockerRemove(ctx context.Context, s wire.DockerSpec, emit func(any) error) error {
	if filepath.Dir(s.Dir) != dockerDir {
		return errors.New("only Docker apps that were made in the panel can be deleted from it")
	}
	unlock, err := a.dockerBegin(s)
	if err != nil {
		return err
	}
	defer unlock()
	vars := s.Vars
	if s.VersionVar != "" {
		vars = merge(vars, map[string]string{s.VersionVar: "none"}) // Compose wants a value, whatever it is
	}
	if err := timed(emit, "Stop", func(line func(string)) error {
		return said(ctx, line, compose(ctx, s.DockerRef, vars, "--profile", "*", "down"))
	}); err != nil {
		return err
	}
	bin := filepath.Join(a.TrashDir, ".docker", fmt.Sprintf("%s-%d", s.Project, time.Now().Unix()))
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		return err
	}
	return errors.Join(moveDir(ctx, s.Dir, bin), os.RemoveAll(a.dockerState(s.Project)))
}

func (a *Agent) emptyDockerTrash(limit time.Time) {
	es, _ := os.ReadDir(filepath.Join(a.TrashDir, ".docker"))
	for _, e := range es {
		_, at, _ := strings.Cut(e.Name()[max(0, strings.LastIndexByte(e.Name(), '-')):], "-")
		if n, err := strconv.ParseInt(at, 10, 64); err == nil && time.Unix(n, 0).Before(limit) {
			os.RemoveAll(filepath.Join(a.TrashDir, ".docker", e.Name()))
		}
	}
}

// installDocker takes Ubuntu's own packages. It leaves a Docker that is there
// alone and only adds Compose to it.
func (a *Agent) installDocker(ctx context.Context, emit func(any) error) error {
	unlock, err := a.lock("/system")
	if err != nil {
		return errors.New("another change to this server is still running")
	}
	defer unlock()
	return timed(emit, "Docker", func(line func(string)) error {
		if exists(dockerSock) && hasCompose(ctx) {
			line("It is there already")
			return nil
		}
		if err := apt(ctx, line, "update"); err != nil {
			return err
		}
		pkgs := []string{"docker.io", "docker-compose-v2"}
		if _, err := exec.LookPath("docker"); err == nil {
			pkgs = []string{"docker-compose-v2"}
			if aptHas(ctx, "docker-compose-plugin") { // Docker's own package source
				pkgs = []string{"docker-compose-plugin"}
			}
		}
		if err := aptInstall(ctx, line, pkgs...); err != nil {
			return err
		}
		if _, err := run(ctx, "systemctl", "enable", "--now", "docker"); err != nil {
			return err
		}
		if !hasCompose(ctx) {
			return errors.New("Docker is installed, but docker compose doesn't work")
		}
		return nil
	})
}

// dockerLogin lets Docker itself check and keep the login, in root's folder.
func dockerLogin(ctx context.Context, l wire.DockerLogin) error {
	if err := l.Validate(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "docker", "login", l.Registry, "--username", l.User, "--password-stdin")
	cmd.Env = append(os.Environ(), "HOME=/root")
	cmd.Stdin = strings.NewReader(l.Password)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		return errors.New(first(msg[strings.LastIndexByte(msg, '\n')+1:], err.Error()))
	}
	return nil
}
