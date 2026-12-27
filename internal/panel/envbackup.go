package panel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Env vars are backed up in two ways: with every backup of an app, and as a
// file to keep elsewhere. The file opens with its own passphrase, so it can be
// put back in another panel after this one is gone.

const (
	envFileKind = "iwos-env-backup"
	stagedLife  = 15 * time.Minute
	minPass     = 12
)

// envFile is what gets downloaded. Only Data is secret.
type envFile struct {
	Kind        string `json:"kind"`
	V           int    `json:"v"`
	Name        string `json:"name"`
	Environment string `json:"environment"`
	At          int64  `json:"at"`
	Salt        []byte `json:"salt"`
	Data        []byte `json:"data"`
}

type envContent struct {
	Vars map[string]storedVar `json:"vars"`
	Text string               `json:"text,omitempty"` // the .env of a Docker app as it was, with its comments
}

// about is checked along with the content, so nobody can relabel a file.
func (f envFile) about() []byte {
	b, _ := json.Marshal([]any{f.Kind, f.V, f.Name, f.Environment, f.At})
	return b
}

var deriving sync.Mutex // one at a time, because each takes 32 MB

func passKey(pass string, salt []byte) []byte {
	deriving.Lock()
	defer deriving.Unlock()
	return argon2.IDKey([]byte(pass), salt, 4, 32<<10, 1, 32)
}

func sealEnv(name, environment, pass string, c envContent) (*envFile, error) {
	if len([]rune(pass)) < minPass {
		return nil, userErr(400, fmt.Sprintf("Use a passphrase of at least %d characters.", minPass))
	}
	f := &envFile{Kind: envFileKind, V: 1, Name: name, Environment: environment, At: now(), Salt: random(16)}
	a, err := newAEAD(passKey(pass, f.Salt))
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	f.Data = seal(a, b, f.about())
	return f, nil
}

func openEnv(f *envFile, pass string) (*envContent, error) {
	if f.Kind != envFileKind || len(f.Salt) != 16 {
		return nil, userErr(400, "That isn't an env var backup from this panel.")
	}
	if f.V != 1 {
		return nil, userErr(400, "That file was made by a newer panel. Update this one first.")
	}
	a, err := newAEAD(passKey(pass, f.Salt))
	if err != nil {
		return nil, err
	}
	b, err := unseal(a, f.Data, f.about())
	if err != nil {
		return nil, userErr(400, "The passphrase is wrong, or the file is damaged.")
	}
	var c envContent
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, userErr(400, "The file is damaged.")
	}
	for k, v := range c.Vars {
		if !wire.ValidEnvKey(k) || len(v.Value) > 64<<10 || strings.ContainsRune(v.Value, 0) {
			return nil, userErr(400, fmt.Sprintf("The file has a variable that can't be stored: %q.", k))
		}
	}
	return &c, nil
}

// envPlace is where env vars live: a set in the panel, or a Docker app's .env.
type envPlace struct {
	Product int64  `json:"product"`
	App     int64  `json:"app"`
	Env     string `json:"env"`
	Server  string `json:"server"`
	Project string `json:"project"`
}

// name is the label without the environment, which a file says separately.
func (sc scope) name() string { return strings.TrimSuffix(sc.label, ", "+sc.Env) }

func (p *Panel) handleEnvExport(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		envPlace
		Pass string
		Code string
	}](r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var c envContent
	var name, label, environment string
	if in.Project != "" {
		sv, a, err := p.dockerTarget(ctx, in.Server, in.Project, false)
		if err != nil {
			return err
		}
		var env wire.DockerEnv
		if err := p.quick(ctx, sv.ID, wire.OpDockerEnv, refTo(a, in.Project), &env); err != nil {
			return err
		}
		c = envContent{asStored(env.Vars), env.Text}
		name, label = in.Project, in.Project+" on "+sv.Name
		if a != nil {
			environment = a.Environment
		}
	} else {
		sc, err := p.scopeOf(ctx, in.Product, in.App, in.Env)
		if err != nil {
			return err
		}
		if c.Vars, _, err = p.readVars(ctx, p.db, sc); err != nil {
			return err
		}
		name, label, environment = sc.name(), sc.label, sc.Env
	}
	if len(c.Vars) == 0 {
		return userErr(400, "There are no env vars to back up yet.")
	}
	if len([]rune(in.Pass)) < minPass {
		return userErr(400, fmt.Sprintf("Use a passphrase of at least %d characters.", minPass))
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	f, err := sealEnv(name, environment, in.Pass, c)
	if err != nil {
		return err
	}
	p.log(r, s, "env.export", label, fmt.Sprintf("values in the file: %d", len(c.Vars)))
	return reply(w, f)
}

func asStored(l []wire.EnvVar) map[string]storedVar {
	m := map[string]storedVar{}
	for _, v := range l {
		m[v.Key] = storedVar{v.Value, true}
	}
	return m
}

// stagedEnv is an opened file that waits for its confirmation, in memory only.
type stagedEnv struct {
	place envPlace
	file  envFile
	envContent
	until int64
}

// handleEnvOpen opens a file for one place. Nothing changes until the restore
// is confirmed, and no value goes back to the browser.
func (p *Panel) handleEnvOpen(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		envPlace
		File envFile
		Pass string
	}](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	c, err := openEnv(&in.File, in.Pass)
	if err != nil {
		return err
	}
	p.staged.Range(func(k, v any) bool {
		if v.(*stagedEnv).until < now() {
			p.staged.Delete(k)
		}
		return true
	})
	id := base64.RawURLEncoding.EncodeToString(random(18))
	p.staged.Store(id, &stagedEnv{in.envPlace, in.File, *c, now() + int64(stagedLife.Seconds())})
	return reply(w, map[string]string{"target": "file:" + id})
}

// envRestore is one restore, looked up again before it runs.
type envRestore struct {
	place envPlace
	label string // what to type
	vars  map[string]storedVar
	text  string
	at    int64
	from  string // set if it comes from another app
	notes []string

	// a set in the panel
	scope scope
	keep  []string // left as they are

	// a Docker app
	spec wire.DockerSpec
	sum  string

	now map[string]storedVar
}

// envRestoreOf reads "file:<staged id>" or "backup:<snapshot id>".
func (p *Panel) envRestoreOf(ctx context.Context, target string) (*envRestore, error) {
	how, id, _ := strings.Cut(target, ":")
	r := &envRestore{}
	switch how {
	case "file":
		v, ok := p.staged.Load(id)
		if !ok || v.(*stagedEnv).until < now() {
			return nil, userErr(http.StatusConflict, "The opened file has expired. Pick it again.")
		}
		f := v.(*stagedEnv)
		r.place, r.vars, r.text, r.at = f.place, maps.Clone(f.Vars), f.Text, f.file.At
		r.from = strings.TrimSuffix(f.file.Name+", "+f.file.Environment, ", ")
	case "backup":
		l, err := p.points(ctx, "s.id=?", targetID(id))
		if err != nil {
			return nil, err
		}
		if len(l) == 0 {
			return nil, errNotFound
		}
		pt := &l[0]
		if r.vars, err = p.pointEnv(ctx, pt); err != nil {
			return nil, err
		}
		if r.vars == nil || pt.AppID == 0 {
			return nil, userErr(http.StatusConflict, "This backup has no env vars. Backups made before version 1.0.2 don't.")
		}
		r.place, r.at = envPlace{App: pt.AppID}, pt.At
	default:
		return nil, errNotFound
	}
	if r.place.Project != "" {
		return r, p.envRestoreDocker(ctx, r)
	}
	return r, p.envRestoreSet(ctx, r)
}

func (p *Panel) envRestoreSet(ctx context.Context, r *envRestore) (err error) {
	if r.scope, err = p.scopeOf(ctx, r.place.Product, r.place.App, r.place.Env); err != nil {
		return err
	}
	r.label = r.scope.label
	if r.from == r.scope.name()+", "+r.scope.Env {
		r.from = ""
	}
	if r.now, _, err = p.readVars(ctx, p.db, r.scope); err != nil {
		return err
	}
	r.keep = []string{"PORT", "HOST"}
	if r.scope.App != 0 {
		dbs, err := p.databases(ctx, r.scope.App)
		if err != nil {
			return err
		}
		if len(dbs) > 0 { // the panel made this login, and it may be a newer one
			r.keep = append(r.keep, dbKeys...)
			r.notes = append(r.notes, "The login of its database stays as it is now.")
		}
	}
	r.notes = append(r.notes, "What is live restarts without downtime.", "The values as they are now stay under History, so this can be undone.")
	r.leave()
	return nil
}

func (p *Panel) envRestoreDocker(ctx context.Context, r *envRestore) error {
	sv, a, err := p.dockerTarget(ctx, r.place.Server, r.place.Project, true)
	if err != nil {
		return err
	}
	if r.spec, err = p.dockerSpec(ctx, sv, a, r.place.Project); err != nil {
		return err
	}
	var env wire.DockerEnv
	if err := p.quick(ctx, sv.ID, wire.OpDockerEnv, r.spec.DockerRef, &env); err != nil {
		return err
	}
	r.label, r.now, r.sum = r.place.Project, asStored(env.Vars), env.Sum
	if name, _, _ := strings.Cut(r.from, ", "); name == r.label && (a == nil || !strings.Contains(r.from, ", ") || strings.HasSuffix(r.from, ", "+a.Environment)) {
		r.from = ""
	}
	for k, v := range r.vars {
		r.vars[k] = storedVar{v.Value, true}
	}
	if r.spec.VersionVar != "" { // that is for a deploy to change
		r.keep = []string{r.spec.VersionVar}
	}
	r.notes = append(r.notes, "What uses them restarts, so the app can be off for a few seconds. If it doesn't come up, the file is put back.", "The file as it is now stays on the server under Earlier versions.")
	r.leave()
	return nil
}

// leave makes the wanted set agree with the present one on what isn't restored.
func (r *envRestore) leave() {
	for _, k := range r.keep {
		if v, ok := r.now[k]; ok {
			r.vars[k] = v
		} else {
			delete(r.vars, k)
		}
	}
}

func (r *envRestore) diff() (added, changed, removed []string) {
	for k, v := range r.vars {
		if old, ok := r.now[k]; !ok {
			added = append(added, k)
		} else if old != v {
			changed = append(changed, k)
		}
	}
	for k := range r.now {
		if _, ok := r.vars[k]; !ok {
			removed = append(removed, k)
		}
	}
	slices.Sort(added)
	slices.Sort(changed)
	slices.Sort(removed)
	return
}

func previewEnvRestore(p *Panel, ctx context.Context, target string) (*Preview, error) {
	r, err := p.envRestoreOf(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Restore the env vars of " + r.label, Type: r.label, Verb: "Restore env vars", TwoFA: true, Goes: []string{}, Notes: []string{}}
	added, changed, removed := r.diff()
	if len(added)+len(changed)+len(removed) == 0 {
		pv.Block = "The env vars are the same as on " + when(r.at) + ". There is nothing to restore."
		return pv, nil
	}
	if len(changed) > 0 {
		pv.Goes = append(pv.Goes, "The present values of "+strings.Join(changed, ", ")+", replaced by those of "+when(r.at))
	}
	if len(removed) > 0 {
		pv.Goes = append(pv.Goes, "Variables that weren't there then: "+strings.Join(removed, ", "))
	}
	if len(added) > 0 {
		pv.Notes = append(pv.Notes, "These come back: "+strings.Join(added, ", ")+".")
	}
	if r.from != "" {
		pv.Notes = append(pv.Notes, "This file is from "+r.from+". Its values can point to the database and accounts of that one.")
	}
	pv.Notes = append(pv.Notes, r.notes...)
	return pv, nil
}

func runEnvRestore(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	r, err := p.envRestoreOf(ctx, target)
	if err != nil {
		return nil, err
	}
	defer p.staged.Delete(strings.TrimPrefix(target, "file:"))
	if r.place.Project != "" {
		added, changed, removed := r.diff()
		req := wire.DockerEnvSave{Spec: r.spec, IfSum: r.sum, Unset: removed, Text: r.text, Apply: true}
		for _, k := range append(added, changed...) {
			req.Set = append(req.Set, wire.EnvVar{Key: k, Value: r.vars[k].Value})
		}
		return p.start(Job{Kind: "docker", Title: "Restore the env vars of " + r.label, ServerID: r.place.Server, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
			return p.call(ctx, r.place.Server, wire.OpDockerEnvSave, req, nil, progress(out))
		})
	}
	jobs, err := p.editEnv(ctx, s.Name, "", r.scope, true, "env.restore", func(cur map[string]storedVar) error {
		clear(cur)
		maps.Copy(cur, r.vars)
		return nil
	})
	if err != nil || len(jobs) == 0 {
		return nil, err
	}
	return jobs[0], nil
}

// --- with a backup of an app

func pointEnvFor(app int64) string { return fmt.Sprintf("snapshot-env:%d", app) }

func (p *Panel) sealPointEnv(ctx context.Context, a *App) ([]byte, error) {
	own, _, err := p.readVars(ctx, p.db, a.scope())
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(own)
	return p.vault.seal(string(b), pointEnvFor(a.ID)), err
}

// pointEnv is nil if the backup has no env vars.
func (p *Panel) pointEnv(ctx context.Context, pt *Point) (map[string]storedVar, error) {
	var box []byte
	if err := p.db.QueryRowContext(ctx, "SELECT env FROM snapshots WHERE id=?", pt.ID).Scan(&box); err != nil || box == nil {
		return nil, err
	}
	plain, err := p.vault.open(box, pointEnvFor(pt.AppID))
	if err != nil {
		return nil, err
	}
	m := map[string]storedVar{}
	return m, json.Unmarshal([]byte(plain), &m)
}
