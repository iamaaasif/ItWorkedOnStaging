package panel

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func base32id(n int) string { return rand.Text()[:n] }

// unique turns a duplicate-name failure into a sentence.
func unique(err error, msg string) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint") {
		return userErr(http.StatusConflict, msg)
	}
	return err
}

// --- products

type Product struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	About string `json:"about"`
	Apps  []App  `json:"apps"`
}

func (p *Panel) products(ctx context.Context) ([]Product, error) {
	ps, err := rows(ctx, p.db, func(r *sql.Rows, v *Product) error { v.Apps = []App{}; return r.Scan(&v.ID, &v.Name, &v.About) },
		"SELECT id,name,about FROM products ORDER BY name COLLATE NOCASE")
	if err != nil {
		return nil, err
	}
	apps, err := p.apps(ctx, "a.deleted_at=0")
	if err != nil {
		return nil, err
	}
	for i := range ps {
		for _, a := range apps {
			if a.ProductID == ps[i].ID {
				ps[i].Apps = append(ps[i].Apps, a)
			}
		}
	}
	if limitOf(ctx) != 0 {
		ps = slices.DeleteFunc(ps, func(v Product) bool { return len(v.Apps) == 0 && !p.reachesProduct(ctx, v.ID) })
	}
	return ps, nil
}

// product is for work on the product itself, so somebody who only reaches one
// of its apps doesn't get it.
func (p *Panel) product(ctx context.Context, id int64) (*Product, error) {
	ps, err := p.products(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ps {
		if ps[i].ID == id && p.reachesProduct(ctx, id) {
			return &ps[i], nil
		}
	}
	return nil, errNotFound
}

func (p *Panel) handleProducts(w http.ResponseWriter, r *http.Request, s *session) error {
	ps, err := p.products(r.Context())
	if err != nil {
		return err
	}
	return reply(w, ps)
}

func (p *Panel) handleProduct(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	ps, err := p.products(r.Context())
	if err != nil {
		return err
	}
	i := slices.IndexFunc(ps, func(v Product) bool { return v.ID == id })
	if i < 0 {
		return errNotFound
	}
	return reply(w, ps[i])
}

func productInput(r *http.Request) (name, about string, err error) {
	in, err := decode[struct{ Name, About string }](r)
	name, about = strings.TrimSpace(in.Name), strings.TrimSpace(in.About)
	if err == nil && (name == "" || len(name) > 60 || len(about) > 300) {
		err = userErr(400, "Give the product a name of up to 60 characters.")
	}
	return
}

func (p *Panel) handleProductAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	name, about, err := productInput(r)
	if err != nil {
		return err
	}
	res, err := p.db.ExecContext(r.Context(), "INSERT INTO products(name,about,created_at) VALUES(?,?,?)", name, about, now())
	if err != nil {
		return unique(err, "There is already a product with that name.")
	}
	id, _ := res.LastInsertId()
	p.log(r, s, "product.add", name, "")
	return reply(w, map[string]int64{"id": id})
}

func (p *Panel) handleProductEdit(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	name, about, err := productInput(r)
	if err != nil {
		return err
	}
	if _, err := p.product(r.Context(), id); err != nil {
		return err
	}
	if _, err := p.db.ExecContext(r.Context(), "UPDATE products SET name=?, about=? WHERE id=?", name, about, id); err != nil {
		return unique(err, "There is already a product with that name.")
	}
	p.log(r, s, "product.edit", name, "")
	return reply(w, nil)
}

// --- apps

type App struct {
	ID          int64        `json:"id"`
	Name        string       `json:"name"`
	ProductID   int64        `json:"productId"`
	Product     string       `json:"product"`
	ServerID    string       `json:"serverId"`
	Server      string       `json:"server"`
	Environment string       `json:"environment"`
	Spec        wire.AppSpec `json:"spec"`
	DeployKey   string       `json:"deployKey"`
	Live        string       `json:"live"`
	Protected   bool         `json:"protected"`
	EnvPending  bool         `json:"envPending"`
	SetupError  string       `json:"setupError"` // why the first setup stopped, while that still matters
	Created     int64        `json:"created"`
	Deleted     int64        `json:"deleted"`
	Last        *Release     `json:"last"`
	Tags        []string     `json:"tags"`
}

type Release struct {
	Number  int64  `json:"number"`
	Name    string `json:"name"`
	JobID   int64  `json:"jobId"`
	Commit  string `json:"commit"`
	Subject string `json:"subject"`
	By      string `json:"by"`
	Status  string `json:"status"` // running, ok, failed; on App.Last also superseded, for a failure followed by a rollback
	Error   string `json:"error"`
	At      int64  `json:"at"`
	Ms      int64  `json:"ms"`
}

func relName(n int64) string { return fmt.Sprintf("r-%04d", n) }

// apps lists apps. where is always a constant from this package.
func (p *Panel) apps(ctx context.Context, where string, args ...any) ([]App, error) {
	list, err := rows(ctx, p.db, func(r *sql.Rows, a *App) error {
		var spec string
		var num sql.NullInt64
		var l Release
		var commit, subject, by, status, errText sql.NullString
		var at, ms, job sql.NullInt64
		if err := r.Scan(&a.ID, &a.Name, &a.ProductID, &a.Product, &a.ServerID, &a.Server, &a.Environment, &spec, &a.DeployKey, &a.Live,
			&a.Protected, &a.EnvPending, &a.Created, &a.Deleted, &a.SetupError, &num, &job, &commit, &subject, &by, &status, &errText, &at, &ms); err != nil {
			return err
		}
		if num.Valid {
			l = Release{num.Int64, relName(num.Int64), job.Int64, commit.String, subject.String, by.String, status.String, errText.String, at.Int64, ms.Int64}
			a.Last = &l
		}
		return json.Unmarshal([]byte(spec), &a.Spec)
	}, `SELECT a.id,a.name,a.product_id,p.name,a.server_id,s.name,a.environment,a.spec,a.deploy_key,a.live,a.protected,a.env_pending,a.created_at,a.deleted_at,
		CASE WHEN EXISTS(SELECT 1 FROM domains WHERE app_id=a.id AND status='active') THEN '' ELSE coalesce((SELECT CASE WHEN status IN ('ok','running') THEN '' ELSE error END
			FROM jobs WHERE app_id=a.id AND kind='setup' AND title LIKE 'Set up %' ORDER BY id DESC LIMIT 1),'') END,
		l.number,l.job_id,l.commit_id,l.subject,l.by,
		CASE WHEN l.status='failed' AND EXISTS(SELECT 1 FROM jobs WHERE app_id=a.id AND id>l.job_id AND kind='rollback' AND status='ok') THEN 'superseded' ELSE l.status END,
		l.error,l.at,l.ms
		FROM apps a JOIN products p ON p.id=a.product_id JOIN servers s ON s.id=a.server_id
		LEFT JOIN releases l ON l.app_id=a.id AND l.number=(SELECT max(number) FROM releases WHERE app_id=a.id)
		WHERE (`+where+`) AND `+inReach(ctx, "a.server_id", "a.product_id")+` ORDER BY a.name`, args...)
	if err != nil {
		return nil, err
	}
	tags, err := p.tags(ctx, "app")
	for i := range list {
		list[i].Tags = append([]string{}, tags[strconv.FormatInt(list[i].ID, 10)]...)
	}
	return list, err
}

func (p *Panel) app(ctx context.Context, id int64) (*App, error) {
	l, err := p.apps(ctx, "a.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &l[0], nil
}

// liveApp is app for actions that need it not to be in the trash.
func (p *Panel) liveApp(r *http.Request) (*App, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	a, err := p.app(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if a.Deleted != 0 {
		return nil, userErr(http.StatusConflict, a.Name+" is in the trash. Restore it first.")
	}
	return a, nil
}

func (p *Panel) handleApps(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.apps(r.Context(), "1=1")
	if err != nil {
		return err
	}
	return reply(w, l)
}

func (p *Panel) handleApp(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	a, err := p.app(r.Context(), id)
	if err != nil {
		return err
	}
	rels, err := rows(r.Context(), p.db, func(r *sql.Rows, l *Release) error {
		err := r.Scan(&l.Number, &l.JobID, &l.Commit, &l.Subject, &l.By, &l.Status, &l.Error, &l.At, &l.Ms)
		l.Name = relName(l.Number)
		return err
	}, "SELECT number,job_id,commit_id,subject,by,status,error,at,ms FROM releases WHERE app_id=? ORDER BY number DESC LIMIT 50", id)
	if err != nil {
		return err
	}
	out := map[string]any{"app": a, "releases": rels, "status": nil, "statusError": ""}
	if a.Deleted == 0 {
		var st wire.AppStatus
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := p.call(ctx, a.ServerID, wire.OpAppStatus, wire.AppRef{App: a.Name}, &st, nil); err != nil {
			out["statusError"] = err.Error()
		} else {
			out["status"] = st
		}
	}
	return reply(w, out)
}

type appInput struct {
	Name        string       `json:"name"`
	ProductID   int64        `json:"productId"`
	ServerID    string       `json:"serverId"`
	Environment string       `json:"environment"`
	Spec        wire.AppSpec `json:"spec"`
	Database    string       `json:"database"`  // empty, "local", or a cluster's ID
	Domain      *domainInput `json:"domain"`    // the address to put it on, if known
	WordPress   *wpInput     `json:"wordpress"` // needed for WordPress
}

type wpInput struct {
	Title    string `json:"title"`
	User     string `json:"user"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func trimSpec(s *wire.AppSpec) {
	for _, f := range []*string{&s.Name, &s.Node, &s.Repo, &s.Branch, &s.Install, &s.Build, &s.Start, &s.HealthPath, &s.Public} {
		*f = strings.TrimSpace(*f)
	}
	if s.Kind == wire.KindWordPress {
		s.Repo = ""
	}
	if !s.UsesPHP() {
		s.PHP = ""
	}
}

// direct says that an app has no releases: its files are edited in place.
func (a *App) direct() bool { return !a.Spec.IsNode() && !a.Spec.FromGit() }

// noReleases is direct, in SQL.
const noReleases = "(json_extract(spec,'$.kind') IN ('wordpress','php','static') AND coalesce(json_extract(spec,'$.repo'),'')='')"

const (
	firstPort = 4100
	wait3     = 3 * time.Minute // for operations that may install a package
)

// createApp saves a new app. Setting it up on its server comes after.
func (p *Panel) createApp(ctx context.Context, in *appInput) (*App, error) {
	in.Spec.Name = in.Name
	trimSpec(&in.Spec)
	in.Spec.Port = firstPort
	if err := in.Spec.Validate(); err != nil {
		return nil, userErr(400, sentence(err))
	}
	if in.Environment != "production" && in.Environment != "staging" {
		return nil, userErr(400, "Pick production or staging.")
	}
	if _, err := p.product(ctx, in.ProductID); err != nil {
		return nil, userErr(400, "Pick a product.")
	}
	sv, err := p.server(ctx, in.ServerID)
	if err != nil {
		return nil, userErr(400, "Pick a server.")
	}
	if err := p.manageable(sv); err != nil {
		return nil, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if in.Spec.Port, err = nextPort(tx, sv.ID); err != nil {
		return nil, err
	}
	spec, _ := json.Marshal(in.Spec)
	res, err := tx.Exec("INSERT INTO apps(name,product_id,server_id,environment,spec,port,protected,created_at) VALUES(?,?,?,?,?,?,?,?)",
		in.Spec.Name, in.ProductID, sv.ID, in.Environment, string(spec), in.Spec.Port, in.Environment == "production", now())
	if err != nil {
		return nil, unique(err, "There is already an app with that name, maybe in the trash.")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return p.app(ctx, id)
}

// nextPort finds room for an app; each takes two ports. The unique index backs
// this up.
func nextPort(tx *sql.Tx, server string) (port int, err error) {
	err = tx.QueryRow("SELECT coalesce(max(port)+2, ?) FROM apps WHERE server_id=?", firstPort, server).Scan(&port)
	return
}

func (p *Panel) handleAppAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[appInput](r)
	if err != nil {
		return err
	}
	if in.Database != "" && in.Database != "local" && !reUUID.MatchString(in.Database) {
		return userErr(400, "Pick a database.")
	}
	wp := in.Spec.Kind == wire.KindWordPress
	if wp {
		if in.WordPress == nil || in.Domain == nil || in.Database == "" {
			return userErr(400, "WordPress needs a domain, a database and a first user.")
		}
		// Checked here so a mistake shows in the form, not halfway through a job.
		check := in.Spec
		check.Name, check.Port = strings.TrimSpace(in.Name), firstPort
		try := wire.AppSetup{Spec: check, URL: "https://" + cleanHost(in.Domain.Host), Title: in.WordPress.Title, User: in.WordPress.User, Email: in.WordPress.Email, Password: in.WordPress.Password,
			DB: wire.Database{Engine: "mysql", Name: "check", User: "check", Password: "check"}}
		if err := try.Validate(); err != nil {
			return userErr(400, sentence(err))
		}
	}
	if in.Domain != nil {
		h := cleanHost(in.Domain.Host)
		if !wire.ValidHost(h) {
			return userErr(400, "That isn't a valid domain name.")
		}
		if l, err := p.domains(noLimit(r.Context()), "d.host=?", h); err != nil {
			return err
		} else if len(l) > 0 {
			return userErr(http.StatusConflict, h+" is already used in the panel.")
		}
	}
	a, err := p.createApp(r.Context(), &in)
	if err != nil {
		return err
	}
	p.log(r, s, "app.add", a.Name, in.Environment+" on "+a.Server)
	ip := clientIP(r)
	job, err := p.start(Job{Kind: "setup", Title: "Set up " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			return p.setupApp(ctx, a, in, s.Name, ip, out)
		})
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"id": a.ID, "job": job})
}

// setupApp does everything a new app needs on its server, up to the point where
// it can be deployed, or for WordPress, used.
func (p *Panel) setupApp(ctx context.Context, a *App, in appInput, who, ip string, out func(wire.Progress)) error {
	if err := p.prepare(ctx, a, out); err != nil {
		return err
	}
	if in.Database != "" {
		if err := p.addDatabase(ctx, a, strings.TrimPrefix(in.Database, "local"), who, ip, false, out); err != nil {
			return err
		}
	}
	if a.Spec.Kind == wire.KindWordPress {
		dbs, err := p.databases(ctx, a.ID)
		if err != nil {
			return err
		}
		env, err := p.effectiveEnv(ctx, a)
		if err != nil {
			return err
		}
		set := wire.AppSetup{Spec: a.Spec, Env: env, DB: dbs[0].wire(), URL: siteURL(in.Domain), Title: in.WordPress.Title, User: in.WordPress.User, Email: in.WordPress.Email, Password: in.WordPress.Password}
		if err := p.call(ctx, a.ServerID, wire.OpAppSetup, set, nil, progress(out)); err != nil {
			return err
		}
	}
	if in.Domain != nil {
		d := *in.Domain
		d.Kind, d.AppID = "app", a.ID
		id, err := p.addDomain(ctx, d)
		if err != nil {
			return err
		}
		return p.setupDomain(ctx, id, out)
	}
	if a.direct() { // nothing is deployed, so switch it on now
		return p.call(ctx, a.ServerID, wire.OpAppActivate, wire.Activate{Spec: a.Spec}, nil, progress(out))
	}
	return nil
}

func siteURL(d *domainInput) string {
	if d.DNS == "auto" {
		return "https://" + cleanHost(d.Host)
	}
	return "http://" + cleanHost(d.Host)
}

// prepare gives an app its user, folders and key, after installing what its
// kind needs.
func (p *Panel) prepare(ctx context.Context, a *App, out func(wire.Progress)) error {
	want := wire.Stack{Nginx: !a.Spec.IsNode()}
	if a.Spec.UsesPHP() {
		want.PHP = []string{a.Spec.PHP}
	}
	if err := p.ensureStack(ctx, a.ServerID, want, out); err != nil {
		return err
	}
	return step(out, "Folders and deploy key", func(func(string)) error { return p.provision(ctx, a.ID) })
}

// ensureStack installs what is missing on a server.
func (p *Panel) ensureStack(ctx context.Context, server string, want wire.Stack, out func(wire.Progress)) error {
	var have wire.Stack
	if err := p.quick(ctx, server, wire.OpStackInfo, nil, &have); err != nil {
		return err
	}
	if have.Caddy && len(want.PHP) == 0 { // domains go through the Caddy that is there
		want.Nginx = false
	}
	missing := want.Nginx && !have.Nginx || want.MariaDB && !have.MariaDB || want.Redis && !have.Redis
	for _, v := range want.PHP {
		missing = missing || !slices.Contains(have.PHP, v)
	}
	if !missing {
		return nil
	}
	return p.call(ctx, server, wire.OpStackInstall, wire.StackInstall{Stack: want}, nil, progress(out))
}

func sentence(err error) string {
	m := err.Error()
	return strings.ToUpper(m[:1]) + m[1:] + "."
}

func (p *Panel) provision(ctx context.Context, id int64) error {
	a, err := p.app(ctx, id)
	if err != nil {
		return err
	}
	var res wire.ProvisionResult
	if err := p.within(ctx, wait3, a.ServerID, wire.OpAppProvision, a.Spec, &res); err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, "UPDATE apps SET deploy_key=? WHERE id=?", res.DeployKey, id)
	return err
}

func (p *Panel) handleAppProvision(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "setup", Title: "Prepare " + a.Server + " for " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error { return p.prepare(ctx, a, out) })
	if err != nil {
		return err
	}
	p.log(r, s, "app.provision", a.Name, a.Server)
	return reply(w, job)
}

func (p *Panel) handleAppEdit(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[wire.AppSpec](r)
	if err != nil {
		return err
	}
	in.Name, in.Port, in.Kind = a.Name, a.Spec.Port, a.Spec.Kind // fixed for the life of the app
	trimSpec(&in)
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	b, _ := json.Marshal(in)
	if _, err := p.db.ExecContext(r.Context(), "UPDATE apps SET spec=? WHERE id=?", string(b), a.ID); err != nil {
		return err
	}
	p.log(r, s, "app.edit", a.Name, "settings")
	old := a.Spec
	a.Spec = in
	if in.IsNode() || a.Live == "" && !a.direct() || p.busy(r.Context(), a.ID) != nil {
		return reply(w, nil) // applies at the next restart or deploy
	}
	job, err := p.start(Job{Kind: "restart", Title: "Apply the settings of " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if in.PHP != old.PHP {
				if err := p.ensureStack(ctx, a.ServerID, wire.Stack{PHP: []string{in.PHP}}, out); err != nil {
					return err
				}
			}
			env, err := p.effectiveEnv(ctx, a)
			if err != nil {
				return err
			}
			if err := p.call(ctx, a.ServerID, wire.OpAppActivate, wire.Activate{Spec: a.Spec, Env: env}, nil, progress(out)); err != nil {
				return err
			}
			return p.reapply(ctx, a.ID)
		})
	if err != nil {
		return err
	}
	return reply(w, job)
}

func (p *Panel) handleAppProtect(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	if _, err := p.db.ExecContext(r.Context(), "UPDATE apps SET protected=1 WHERE id=?", a.ID); err != nil {
		return err
	}
	p.log(r, s, "app.protect", a.Name, "")
	return reply(w, nil)
}

// progress passes an agent's streamed steps on to a job.
func progress(out func(wire.Progress)) func(json.RawMessage) {
	return func(b json.RawMessage) {
		var l wire.Progress
		if json.Unmarshal(b, &l) == nil {
			out(l)
		}
	}
}

func (p *Panel) busy(ctx context.Context, app int64) error {
	var n int
	if err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE app_id=? AND status='running'", app).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return userErr(http.StatusConflict, "Another change to this app is still running.")
	}
	return nil
}

func (p *Panel) handleDeploy(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	if !a.Spec.FromGit() {
		return userErr(http.StatusConflict, a.Name+" has no Git repository to deploy from. Change its files on the Files page.")
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	if _, ok := p.hub.get(a.ServerID); !ok {
		return userErr(http.StatusConflict, a.Server+" is offline, so it can't take a deploy now.")
	}
	var num int64
	if err := p.db.QueryRowContext(r.Context(), `INSERT INTO releases(app_id,number,job_id,by,status,at)
		SELECT ?, coalesce(max(number),0)+1, 0, ?, 'running', ? FROM releases WHERE app_id=? RETURNING number`, a.ID, s.Name, now(), a.ID).Scan(&num); err != nil {
		return err
	}
	name := relName(num)
	job, err := p.start(Job{Kind: "deploy", Title: "Deploy " + a.Name + " " + name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			begin := time.Now()
			var info wire.ReleaseInfo
			env, err := p.effectiveEnv(ctx, a)
			if err == nil {
				err = p.call(ctx, a.ServerID, wire.OpAppDeploy, wire.Deploy{Spec: a.Spec, Release: name, Env: env}, &info, progress(out))
			}
			status, msg := "ok", ""
			if err != nil {
				status, msg = "failed", err.Error()
			}
			if _, e := p.db.Exec("UPDATE releases SET status=?,error=?,commit_id=?,subject=?,ms=? WHERE app_id=? AND number=?",
				status, msg, info.Commit, info.Subject, time.Since(begin).Milliseconds(), a.ID, num); e != nil {
				return errors.Join(err, e)
			}
			if err != nil {
				return err
			}
			return p.nowLive(a.ID, name)
		})
	if err != nil {
		_, _ = p.db.Exec("UPDATE releases SET status='failed' WHERE app_id=? AND number=?", a.ID, num)
		return err
	}
	if _, err := p.db.Exec("UPDATE releases SET job_id=? WHERE app_id=? AND number=?", job.ID, a.ID, num); err != nil {
		return err
	}
	p.log(r, s, "app.deploy", a.Name, name+" from "+a.Spec.Branch)
	return reply(w, job)
}

func (p *Panel) nowLive(app int64, rel string) error {
	_, err := p.db.Exec("UPDATE apps SET live=?, env_pending=0 WHERE id=?", rel, app)
	return err
}

// activate starts a job that puts a release live again. An empty release means
// restart the current one, which also applies saved env vars.
func (p *Panel) activate(who string, a *App, rel, kind, title string) (*Job, error) {
	return p.start(Job{Kind: kind, Title: title, AppID: a.ID, ServerID: a.ServerID, By: who},
		func(ctx context.Context, out func(wire.Progress)) error {
			env, err := p.effectiveEnv(ctx, a)
			if err != nil {
				return err
			}
			op := wire.OpAppActivate
			if kind == "restore" {
				op = wire.OpAppRestore
			}
			var info wire.ReleaseInfo
			if err := p.call(ctx, a.ServerID, op, wire.Activate{Spec: a.Spec, Release: rel, Env: env}, &info, progress(out)); err != nil {
				return err
			}
			if kind == "restore" {
				if _, err := p.db.Exec("UPDATE apps SET deleted_at=0 WHERE id=?", a.ID); err != nil {
					return err
				}
			}
			return p.nowLive(a.ID, info.Release)
		})
}

func (p *Panel) handleRollback(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ Release string }](r)
	if err != nil {
		return err
	}
	if !wire.ValidRelease(in.Release) || in.Release == a.Live {
		return userErr(400, "Pick an earlier release.")
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	job, err := p.activate(s.Name, a, in.Release, "rollback", "Roll back "+a.Name+" to "+in.Release)
	if err != nil {
		return err
	}
	p.log(r, s, "app.rollback", a.Name, a.Live+" to "+in.Release)
	return reply(w, job)
}

func (p *Panel) handleRestart(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	if a.Live == "" && !a.direct() {
		return userErr(http.StatusConflict, "Deploy the app first.")
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	job, err := p.activate(s.Name, a, "", "restart", "Restart "+a.Name)
	if err != nil {
		return err
	}
	p.log(r, s, "app.restart", a.Name, "")
	return reply(w, job)
}

func (p *Panel) handleAppRestore(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	a, err := p.app(r.Context(), id)
	if err != nil {
		return err
	}
	if a.Deleted == 0 {
		return userErr(http.StatusConflict, a.Name+" isn't in the trash.")
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	job, err := p.activate(s.Name, a, "", "restore", "Restore "+a.Name+" from the trash")
	if err != nil {
		return err
	}
	p.log(r, s, "app.restore", a.Name, "")
	return reply(w, job)
}

func (p *Panel) handleAppLogs(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	return p.streamLines(w, r, a.ServerID, wire.OpAppLogs, wire.AppRef{App: a.Name})
}

// streamLines follows a log on a server for as long as the page is open.
func (p *Panel) streamLines(w http.ResponseWriter, r *http.Request, server, op string, in any) error {
	st := newSSE(w)
	st.send("ready", true)
	ctx, cancel := context.WithTimeout(r.Context(), sessionLife)
	defer cancel()
	// A slow browser must not hold up the server's link, so lines are dropped
	// when it falls behind.
	ch := make(chan event, 1000)
	done := make(chan error, 1)
	go func() {
		done <- p.call(ctx, server, op, in, nil, func(b json.RawMessage) {
			select {
			case ch <- event{"line", b}:
			default:
			}
		})
		select {
		case ch <- event{"end", nil}:
		case <-ctx.Done():
		}
	}()
	return st.follow(ctx, ch, func(e event) bool {
		if e.Topic == "end" {
			msg := "The log stream ended."
			if err := <-done; err != nil {
				msg = err.Error()
			}
			st.send("end", msg)
			return false
		}
		st.sendRaw("line", e.Data)
		return true
	})
}

// handleAppURL moves a WordPress site to another of its domains.
func (p *Panel) handleAppURL(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ Host string }](r)
	if err != nil {
		return err
	}
	l, err := p.domains(r.Context(), "d.app_id=? AND d.host=?", a.ID, cleanHost(in.Host))
	if err != nil {
		return err
	}
	if a.Spec.Kind != wire.KindWordPress || len(l) == 0 || l[0].Status != "active" {
		return userErr(http.StatusConflict, "Add the domain to this app first, and wait until it works.")
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	to := siteURL(&domainInput{Host: l[0].Host, DNS: l[0].DNS})
	job, err := p.start(Job{Kind: "setup", Title: "Move " + a.Name + " to " + to, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			return p.call(ctx, a.ServerID, wire.OpAppURL, wire.AppURL{Spec: a.Spec, URL: to}, nil, progress(out))
		})
	if err != nil {
		return err
	}
	p.log(r, s, "app.url", a.Name, to)
	return reply(w, job)
}
