package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// This notices when the code of an app under PM2 or systemd changes, whoever
// changed it, and tells the panel how the app was afterwards. It only reads.
// In a Git copy the commit says so. Elsewhere, such as where a pipeline copies
// files to, it's the sizes and times of the code files.

// updatePace is the time between two looks. The limits below count looks.
var updatePace = 20 * time.Second

const (
	listEvery   = 15  // looks between two lists of all apps, when nothing goes on
	filesEvery  = 3   // looks between two walks through folders without Git
	calmLooks   = 3   // it runs for this long: it's fine
	failLooks   = 3   // given up by what runs it
	downLooks   = 15  // stopped, which a script may do for the time of a build
	crashLooks  = 4   // looks that found it restarted
	waitLooks   = 45  // new code, but no restart
	forgetLooks = 180 // for how long a broken app is followed
)

// knownApp is what an app was at the last look.
type knownApp struct {
	Name    string `json:"name"`
	Dir     string `json:"dir"` // where its code is
	Version string `json:"version"`
	Runs    bool   `json:"runs"`   // in the last list
	Up      bool   `json:"up"`     // when the version was read, so before a change
	Looked  int64  `json:"looked"` // when the version was read
	Seen    int64  `json:"seen"`   // when it was last in the list
}

// change is an update that isn't over, of all apps in one folder.
type change struct {
	Dir      string         `json:"dir"`
	From     string         `json:"from"`
	To       string         `json:"to"`
	Apps     []string       `json:"apps"`
	Up       bool           `json:"up"` // it ran before
	At       int64          `json:"at"` // the code changed after this
	Restarts map[string]int `json:"restarts"`
	Told     string         `json:"told"`

	Calm, Failed, Down, Crashes, Looks int
}

type updateBook struct {
	mu    sync.Mutex
	Apps  map[string]*knownApp `json:"apps"`
	Open  map[string]*change   `json:"open"`
	Queue []wire.AppUpdate     `json:"queue"` // until the panel has them
}

func (a *Agent) saveUpdates() {
	b, err := json.Marshal(&a.updates)
	if err == nil {
		tmp := a.file("updates.json.new")
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, a.file("updates.json"))
		}
	}
	if err != nil {
		a.Log.Warn("couldn't save what is known of updates", "err", err)
	}
}

func runKey(r wire.RunRef) string { return r.Runner + "|" + r.Home + "|" + r.Name }

func (a *Agent) watchUpdates(ctx context.Context) {
	b := &a.updates
	b.mu.Lock()
	_ = json.Unmarshal([]byte(readFile(a.file("updates.json"))), b)
	if b.Apps == nil {
		b.Apps = map[string]*knownApp{}
	}
	if b.Open == nil {
		b.Open = map[string]*change{}
	}
	b.mu.Unlock()
	for n := 0; ; n++ {
		a.lookForUpdates(ctx, n)
		select {
		case <-ctx.Done():
			return
		case <-time.After(updatePace):
		}
	}
}

// lookForUpdates is one look. Files are read without the lock, which only
// guards against sendUpdates.
func (a *Agent) lookForUpdates(ctx context.Context, n int) {
	b, dirty := &a.updates, false
	var list []wire.RunApp
	refresh := func() {
		l, err := a.runApps(ctx)
		if err != nil || ctx.Err() != nil {
			return
		}
		list = l
	}
	if n%listEvery == 0 || len(b.Open) > 0 {
		refresh()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t := time.Now().Unix()
	for _, x := range list {
		dir := codeDir(x.Dir, x.Start)
		if dir == "" {
			continue
		}
		k := b.Apps[runKey(x.RunRef)]
		if k == nil {
			k, dirty = &knownApp{Name: x.Name, Dir: dir, Version: codeVersion(dir), Up: x.State == "running", Looked: t}, true
			b.Apps[runKey(x.RunRef)] = k
		}
		k.Runs = x.State == "running"
		if k.Dir != dir && b.Open[k.Dir] == nil { // a folder per release
			k.Dir = dir
		}
		k.Seen = t
	}
	seen := map[string]string{}
	for key, k := range b.Apps {
		if b.Open[k.Dir] == nil && t-k.Seen > 86400 && len(list) > 0 {
			delete(b.Apps, key)
			dirty = true
			continue
		}
		if gitDir(k.Dir) == "" && n%filesEvery != 0 {
			continue
		}
		v, ok := seen[k.Dir]
		if !ok {
			v = codeVersion(k.Dir)
			seen[k.Dir] = v
		}
		if v == "" || v == k.Version { // empty while files are being replaced
			if k.Looked = t; b.Open[k.Dir] == nil && k.Up != k.Runs {
				k.Up, dirty = k.Runs, true
			}
			continue
		}
		dirty = true
		c := b.Open[k.Dir]
		if c == nil {
			c = &change{Dir: k.Dir, From: k.Version, Restarts: map[string]int{}}
			b.Open[k.Dir] = c
		}
		if !slices.Contains(c.Apps, key) {
			c.Apps = append(c.Apps, key)
			slices.Sort(c.Apps)
		}
		if c.To != v {
			*c = change{Dir: c.Dir, From: c.From, To: v, Apps: c.Apps, Up: c.Up, Told: c.Told, At: k.Looked, Restarts: c.Restarts}
		}
		c.Up = c.Up || k.Up
		k.Version, k.Looked = v, t
	}
	if len(b.Open) > 0 && list == nil {
		refresh()
	}
	for dir, c := range b.Open {
		if list == nil {
			break
		}
		if c.From == c.To && c.Told == "" { // back to where it was, such as a failed deploy
			delete(b.Open, dir)
			dirty = true
			continue
		}
		state, over := c.look(list)
		if state != "" && state != c.Told {
			u := wire.AppUpdate{Dir: dir, State: state}
			for _, key := range c.Apps {
				if k := b.Apps[key]; k != nil {
					u.Apps = append(u.Apps, k.Name)
				}
			}
			a.describe(ctx, &u)
			if b.Queue = append(b.Queue, u); len(b.Queue) > 50 {
				b.Queue = b.Queue[1:]
			}
			c.Told, dirty = state, true
		}
		if over {
			delete(b.Open, dir)
			dirty = true
		}
	}
	if dirty {
		a.saveUpdates()
	}
}

// look goes by how the apps are now. It gives the state to tell about, if
// there is one, and whether that was all.
func (c *change) look(list []wire.RunApp) (string, bool) {
	c.Looks++
	running, failed, restarted, again := true, false, false, false
	for _, key := range c.Apps {
		i := slices.IndexFunc(list, func(x wire.RunApp) bool { return runKey(x.RunRef) == key })
		if i < 0 {
			running = false
			continue
		}
		x := list[i]
		running = running && x.State == "running"
		failed = failed || x.State == "failed"
		restarted = restarted || x.Since >= c.At
		if n, ok := c.Restarts[key]; ok && x.Restarts > n {
			again = true
		}
		c.Restarts[key] = x.Restarts
	}
	count := func(n *int, on bool) {
		if *n++; !on {
			*n = 0
		}
	}
	if again {
		c.Crashes++
	}
	count(&c.Calm, running && !again)
	count(&c.Failed, failed)
	count(&c.Down, !running)
	bad := c.Told == wire.UpdateStopped || c.Told == wire.UpdateCrashes
	switch {
	case c.Calm >= calmLooks && bad:
		return wire.UpdateBack, true
	case c.Calm >= calmLooks && restarted:
		return wire.UpdateRuns, true
	case c.Calm >= calmLooks && c.Looks >= waitLooks:
		return wire.UpdateWaits, true
	case c.Looks >= forgetLooks:
		return "", true
	case bad || !c.Up: // told already, or it didn't run before either
		return "", false
	case c.Crashes >= crashLooks:
		return wire.UpdateCrashes, false
	case c.Failed >= failLooks || c.Down >= downLooks:
		return wire.UpdateStopped, false
	}
	return "", false
}

// sendUpdates passes on what there is to tell while the link is up.
func (a *Agent) sendUpdates(ctx context.Context, peer *wire.Peer) {
	b := &a.updates
	for {
		b.mu.Lock()
		next := slices.Clone(b.Queue)
		b.mu.Unlock()
		if len(next) > 0 {
			u := next[0]
			if peer.Event(ctx, wire.EvUpdate, u) != nil {
				return
			}
			b.mu.Lock()
			if len(b.Queue) > 0 && b.Queue[0].Dir == u.Dir && b.Queue[0].State == u.State && b.Queue[0].Commit == u.Commit {
				b.Queue = b.Queue[1:]
			}
			a.saveUpdates()
			b.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// describe adds the commit. Git runs as whoever owns the folder, because its
// config can name programs to run.
func (a *Agent) describe(ctx context.Context, u *wire.AppUpdate) {
	git := gitDir(u.Dir)
	if git == "" {
		return
	}
	u.Commit = gitCommit(git)
	u.Branch, _ = strings.CutPrefix(strings.TrimSpace(readSome(filepath.Join(git, "HEAD"))), "ref: refs/heads/")
	if strings.HasPrefix(u.Branch, "ref:") || u.Branch == u.Commit || len(u.Branch) > 200 {
		u.Branch = ""
	}
	_, _, name, home := ownerOf(git)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "runuser", "-u", name, "--", "git", "--no-pager", "-c", "core.fsmonitor=false", "-c", "log.showSignature=false", "log", "-1", "--no-color", "--format=%an%x00%s", u.Commit)
	cmd.Dir = u.Dir
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=" + home, "USER=" + name, "LC_ALL=C.UTF-8", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0"}
	out, err := cmd.Output()
	if err != nil || len(out) > 64<<10 {
		return // the commit's number is enough
	}
	author, message, _ := strings.Cut(strings.TrimSpace(string(out)), "\x00")
	u.Author, u.Message = clipTo(author, 200), clipTo(message, 1000)
}

func clipTo(s string, n int) string {
	return strings.ToValidUTF8(s[:min(n, len(s))], "")
}

// readSome reads a small file of an app. Anything else, such as a pipe, which
// would block, reads as empty.
func readSome(p string) string {
	h, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer h.Close()
	if in, err := h.Stat(); err != nil || !in.Mode().IsRegular() {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(h, 4<<20))
	return string(b)
}

// wide folders hold more than one app, or a person's own things.
var wide = regexp.MustCompile(`^/($|root$|home$|home/[^/]+$|var$|opt$|srv$|mnt$|tmp$|(usr|bin|sbin|lib|etc|snap)(/|$))`)

// gitDir finds the .git folder for an app, which can run from a folder further
// down in the copy.
func gitDir(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	for at := filepath.Clean(dir); at != "/"; at = filepath.Dir(at) {
		git := filepath.Join(at, ".git")
		in, err := os.Stat(git)
		if err != nil {
			continue
		}
		if at != filepath.Clean(dir) && wide.MatchString(at) {
			return ""
		}
		if in.IsDir() {
			return git
		}
		// A worktree or a submodule names the folder in a file.
		if to, ok := strings.CutPrefix(strings.TrimSpace(readSome(git)), "gitdir: "); ok {
			if !filepath.IsAbs(to) {
				to = filepath.Join(at, to)
			}
			return filepath.Clean(to)
		}
		return ""
	}
	return ""
}

var (
	reCommit = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	reRef    = regexp.MustCompile(`^refs/[A-Za-z0-9._/+@#=-]+$`)
)

func gitCommit(git string) string {
	head := strings.TrimSpace(readSome(filepath.Join(git, "HEAD")))
	ref, ok := strings.CutPrefix(head, "ref: ")
	if !ok {
		if reCommit.MatchString(head) {
			return head
		}
		return ""
	}
	if !reRef.MatchString(ref) || strings.Contains(ref, "..") {
		return ""
	}
	dirs := []string{git}
	if c := strings.TrimSpace(readSome(filepath.Join(git, "commondir"))); c != "" { // of a worktree
		if !filepath.IsAbs(c) {
			c = filepath.Join(git, c)
		}
		dirs = append(dirs, c)
	}
	for _, d := range dirs {
		if s := strings.TrimSpace(readSome(filepath.Join(d, ref))); reCommit.MatchString(s) {
			return s
		}
	}
	for _, d := range dirs {
		for l := range strings.Lines(readSome(filepath.Join(d, "packed-refs"))) {
			if s, name, _ := strings.Cut(strings.TrimSpace(l), " "); name == ref && reCommit.MatchString(s) {
				return s
			}
		}
	}
	return ""
}

// codeDir is the folder with an app's code. What runs an app often started in
// another one, such as somebody's home.
func codeDir(dir, start string) string {
	if dir = cleanDir(dir); dir != "" {
		// An app can lie right in somebody's home, but a package.json there often
		// has nothing to do with it.
		here := !wide.MatchString(dir) || slices.ContainsFunc(strings.Fields(start), func(f string) bool { return filepath.Dir(f) == dir })
		if here && (exists(filepath.Join(dir, "package.json")) || gitDir(dir) != "") {
			return dir
		}
	}
	for _, f := range strings.Fields(start) {
		if !filepath.IsAbs(f) {
			continue
		}
		from, _, inside := strings.Cut(filepath.Clean(f), "/node_modules/")
		if !inside {
			from = filepath.Dir(from)
		}
		for at := from; at != "" && !wide.MatchString(at); at = filepath.Dir(at) {
			if exists(filepath.Join(at, "package.json")) || exists(filepath.Join(at, ".git")) {
				return at
			}
		}
	}
	if wide.MatchString(dir) {
		return ""
	}
	return dir
}

func cleanDir(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Clean(dir)
}

// codeVersion changes when the code does. It is the commit, or a sum over the
// code files where there is no Git.
func codeVersion(dir string) string {
	if git := gitDir(dir); git != "" {
		return gitCommit(git)
	}
	return filesVersion(dir)
}

var (
	codeFile = regexp.MustCompile(`(?i)(\.(js|mjs|cjs|jsx|ts|mts|cts|tsx|vue|svelte|php|py|rb|go|java|jar|cs|dll|graphql|sql|ejs|hbs|pug|twig)|^(package|package-lock|composer|tsconfig)\.json|^(yarn|composer|Gemfile|poetry|bun)\.lock|^bun\.lockb|^pnpm-lock\.yaml|^requirements\.txt|^BUILD_ID)$`)
	// notCode is what an app writes itself, or what an install brings.
	notCode = regexp.MustCompile(`(?i)^(node_modules|vendor|uploads?|logs?|te?mp|cache|sessions?|storage|data|backups?|coverage|__pycache__|venv|\..*)$`)
)

const maxCodeFiles = 20_000

func filesVersion(dir string) string {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	h, n := sha256.New(), 0
	fmt.Fprintln(h, real)
	add := func(p string, in fs.FileInfo) {
		fmt.Fprintln(h, p, in.Size(), in.ModTime().UnixNano())
	}
	_ = filepath.WalkDir(real, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if n++; n > maxCodeFiles {
			return fs.SkipAll
		}
		if d.IsDir() {
			if p != real && notCode.MatchString(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && codeFile.MatchString(d.Name()) {
			if in, err := d.Info(); err == nil {
				add(p, in)
			}
		}
		return nil
	})
	if in, err := os.Lstat(filepath.Join(real, ".next/BUILD_ID")); err == nil {
		add("BUILD_ID", in)
	}
	return "files " + hex.EncodeToString(h.Sum(nil))
}
