package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// scope says which set of env vars is meant. App 0 is the set shared by every
// app of the product in one environment.
type scope struct {
	Product int64
	App     int64
	Env     string
	label   string
}

type EnvVar struct {
	Key     string `json:"key"`
	Value   string `json:"value"` // empty for secrets
	Secret  bool   `json:"secret"`
	Shared  bool   `json:"shared"` // comes from the product
	By      string `json:"by"`
	Updated int64  `json:"updated"`
}

type storedVar struct {
	Value  string `json:"value"`
	Secret bool   `json:"secret"`
}

func (sc scope) purpose() string { return fmt.Sprintf("env:%d:%d:%s", sc.Product, sc.App, sc.Env) }

func (p *Panel) scopeOf(ctx context.Context, product, app int64, env string) (scope, error) {
	if app != 0 {
		a, err := p.app(ctx, app)
		if err != nil {
			return scope{}, err
		}
		if a.Deleted != 0 {
			return scope{}, userErr(http.StatusConflict, a.Name+" is in the trash. Restore it first.")
		}
		return scope{a.ProductID, a.ID, a.Environment, a.Name}, nil
	}
	if env != "production" && env != "staging" {
		return scope{}, userErr(400, "Pick production or staging.")
	}
	v, err := p.product(ctx, product)
	if err != nil {
		return scope{}, err
	}
	return scope{v.ID, 0, env, v.Name + " shared, " + env}, nil
}

func (p *Panel) queryScope(r *http.Request) (scope, error) {
	q := r.URL.Query()
	prod, _ := strconv.ParseInt(q.Get("product"), 10, 64)
	app, _ := strconv.ParseInt(q.Get("app"), 10, 64)
	return p.scopeOf(r.Context(), prod, app, q.Get("env"))
}

// readVars returns one set, decrypted.
func (p *Panel) readVars(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, sc scope) (map[string]storedVar, []EnvVar, error) {
	r, err := q.QueryContext(ctx, "SELECT key,value,secret,updated_by,updated_at FROM env_vars WHERE product_id=? AND app_id=? AND environment=? ORDER BY key", sc.Product, sc.App, sc.Env)
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	m, list := map[string]storedVar{}, []EnvVar{}
	for r.Next() {
		var v EnvVar
		var box []byte
		if err := r.Scan(&v.Key, &box, &v.Secret, &v.By, &v.Updated); err != nil {
			return nil, nil, err
		}
		plain, err := p.vault.open(box, sc.purpose()+":"+v.Key)
		if err != nil {
			return nil, nil, fmt.Errorf("env var %s: %w", v.Key, err)
		}
		m[v.Key] = storedVar{plain, v.Secret}
		if !v.Secret {
			v.Value = plain
		}
		v.Shared = sc.App == 0
		list = append(list, v)
	}
	return m, list, r.Err()
}

// effectiveEnv is what an app really gets: shared values, then its own on top.
func (p *Panel) effectiveEnv(ctx context.Context, a *App) ([]wire.EnvVar, error) {
	all, _, err := p.readVars(ctx, p.db, scope{Product: a.ProductID, Env: a.Environment})
	if err != nil {
		return nil, err
	}
	own, _, err := p.readVars(ctx, p.db, scope{Product: a.ProductID, App: a.ID, Env: a.Environment})
	if err != nil {
		return nil, err
	}
	for k, v := range own {
		all[k] = v
	}
	out := make([]wire.EnvVar, 0, len(all))
	for k, v := range all {
		out = append(out, wire.EnvVar{Key: k, Value: v.Value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (p *Panel) handleEnv(w http.ResponseWriter, r *http.Request, s *session) error {
	sc, err := p.queryScope(r)
	if err != nil {
		return err
	}
	_, own, err := p.readVars(r.Context(), p.db, sc)
	if err != nil {
		return err
	}
	shared := []EnvVar{}
	if sc.App != 0 {
		if _, shared, err = p.readVars(r.Context(), p.db, scope{Product: sc.Product, Env: sc.Env}); err != nil {
			return err
		}
	}
	return reply(w, map[string]any{"vars": own, "shared": shared})
}

// handleEnvReveal answers only shortly after a fresh 2FA code.
func (p *Panel) handleEnvReveal(w http.ResponseWriter, r *http.Request, s *session) error {
	if s.elevated < now() {
		return userErr(http.StatusForbidden, "Enter a 2FA code to see secrets.")
	}
	sc, err := p.queryScope(r)
	if err != nil {
		return err
	}
	m, _, err := p.readVars(r.Context(), p.db, sc)
	if err != nil {
		return err
	}
	out := map[string]string{}
	for k, v := range m {
		if v.Secret {
			out[k] = v.Value
		}
	}
	p.log(r, s, "env.reveal", sc.label, "values shown: "+strconv.Itoa(len(out)))
	return reply(w, out)
}

type envChange struct {
	Set []struct {
		Key    string `json:"key"`
		Value  string `json:"value"`
		Secret bool   `json:"secret"`
	} `json:"set"`
	Unset []string `json:"unset"`
}

func (p *Panel) handleEnvSave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Product int64  `json:"product"`
		App     int64  `json:"app"`
		Env     string `json:"env"`
		Apply   bool   `json:"apply"`
		envChange
	}](r)
	if err != nil {
		return err
	}
	sc, err := p.scopeOf(r.Context(), in.Product, in.App, in.Env)
	if err != nil {
		return err
	}
	for _, v := range in.Set {
		switch {
		case !wire.ValidEnvKey(v.Key):
			return userErr(400, fmt.Sprintf("%q isn't a valid name. Use letters, digits and underscores.", v.Key))
		case v.Key == "PORT" || v.Key == "HOST":
			return userErr(400, v.Key+" is set by the panel, because each release starts on its own port.")
		case len(v.Value) > 64<<10 || strings.ContainsRune(v.Value, 0):
			return userErr(400, "The value of "+v.Key+" is too long or has characters that can't be stored.")
		}
	}
	jobs, err := p.changeEnv(r, s, sc, in.Apply, "env.save", func(cur map[string]storedVar) error {
		for _, k := range in.Unset {
			delete(cur, k)
		}
		for _, v := range in.Set {
			cur[v.Key] = storedVar{v.Value, v.Secret}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"jobs": jobs})
}

// changeEnv edits one set in a transaction, keeps the version before it for
// rollback, and restarts what is running if asked to.
func (p *Panel) changeEnv(r *http.Request, s *session, sc scope, apply bool, action string, edit func(map[string]storedVar) error) ([]*Job, error) {
	return p.editEnv(r.Context(), s.Name, clientIP(r), sc, apply, action, edit)
}

func (p *Panel) editEnv(ctx context.Context, who, ip string, sc scope, apply bool, action string, edit func(map[string]storedVar) error) ([]*Job, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	before, _, err := p.readVars(ctx, tx, sc)
	if err != nil {
		return nil, err
	}
	after := map[string]storedVar{}
	for k, v := range before {
		after[k] = v
	}
	if err := edit(after); err != nil {
		return nil, err
	}
	var added, changed, removed []string
	for k, v := range after {
		old, had := before[k]
		if had && old == v {
			continue
		}
		if had {
			changed = append(changed, k)
		} else {
			added = append(added, k)
		}
		if _, err := tx.Exec(`INSERT INTO env_vars(product_id,app_id,environment,key,value,secret,updated_by,updated_at) VALUES(?,?,?,?,?,?,?,?)
			ON CONFLICT DO UPDATE SET value=excluded.value,secret=excluded.secret,updated_by=excluded.updated_by,updated_at=excluded.updated_at`,
			sc.Product, sc.App, sc.Env, k, p.vault.seal(v.Value, sc.purpose()+":"+k), v.Secret, who, now()); err != nil {
			return nil, err
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			removed = append(removed, k)
			if _, err := tx.Exec("DELETE FROM env_vars WHERE product_id=? AND app_id=? AND environment=? AND key=?", sc.Product, sc.App, sc.Env, k); err != nil {
				return nil, err
			}
		}
	}
	jobs := []*Job{}
	if len(added)+len(changed)+len(removed) == 0 {
		return jobs, nil
	}
	var parts []string // names only, never values
	for _, g := range []struct {
		what string
		keys []string
	}{{"added", added}, {"changed", changed}, {"removed", removed}} {
		if len(g.keys) > 0 {
			sort.Strings(g.keys)
			parts = append(parts, g.what+" "+strings.Join(g.keys, ", "))
		}
	}
	what := strings.Join(parts, "; ")
	snap, _ := json.Marshal(before)
	if _, err := tx.Exec("INSERT INTO env_history(product_id,app_id,environment,at,by,changes,snapshot) VALUES(?,?,?,?,?,?,?)",
		sc.Product, sc.App, sc.Env, now(), who, what, p.vault.seal(string(snap), sc.purpose()+":history")); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("UPDATE apps SET env_pending=1 WHERE (live<>'' OR "+noReleases+") AND deleted_at=0 AND product_id=? AND environment=? AND (?=0 OR id=?)", sc.Product, sc.Env, sc.App, sc.App); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	p.audit(ctx, who, ip, action, sc.label, what)
	if !apply {
		return jobs, nil
	}
	apps, err := p.apps(ctx, "a.env_pending=1 AND a.deleted_at=0 AND a.product_id=? AND a.environment=? AND (?=0 OR a.id=?)", sc.Product, sc.Env, sc.App, sc.App)
	if err != nil {
		return nil, err
	}
	for i := range apps {
		if p.busy(ctx, apps[i].ID) != nil {
			continue // stays marked as pending
		}
		j, err := p.activate(who, &apps[i], "", "restart", "Restart "+apps[i].Name+" with new env vars")
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

type envVersion struct {
	ID      int64  `json:"id"`
	At      int64  `json:"at"`
	By      string `json:"by"`
	Changes string `json:"changes"`
}

func (p *Panel) handleEnvHistory(w http.ResponseWriter, r *http.Request, s *session) error {
	sc, err := p.queryScope(r)
	if err != nil {
		return err
	}
	l, err := rows(r.Context(), p.db, func(r *sql.Rows, v *envVersion) error { return r.Scan(&v.ID, &v.At, &v.By, &v.Changes) },
		"SELECT id,at,by,changes FROM env_history WHERE product_id=? AND app_id=? AND environment=? ORDER BY id DESC LIMIT 50", sc.Product, sc.App, sc.Env)
	if err != nil {
		return err
	}
	return reply(w, l)
}

// handleEnvRollback puts a set back to how it was before one change.
func (p *Panel) handleEnvRollback(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		ID    int64
		Apply bool
	}](r)
	if err != nil {
		return err
	}
	var prod, app int64
	var env string
	var box []byte
	if err := p.db.QueryRowContext(r.Context(), "SELECT product_id,app_id,environment,snapshot FROM env_history WHERE id=?", in.ID).Scan(&prod, &app, &env, &box); err != nil {
		return errNotFound
	}
	sc, err := p.scopeOf(r.Context(), prod, app, env)
	if err != nil {
		return err
	}
	plain, err := p.vault.open(box, sc.purpose()+":history")
	if err != nil {
		return err
	}
	old := map[string]storedVar{}
	if err := json.Unmarshal([]byte(plain), &old); err != nil {
		return err
	}
	jobs, err := p.changeEnv(r, s, sc, in.Apply, "env.rollback", func(cur map[string]storedVar) error {
		clear(cur)
		for k, v := range old {
			cur[k] = v
		}
		return nil
	})
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"jobs": jobs})
}
