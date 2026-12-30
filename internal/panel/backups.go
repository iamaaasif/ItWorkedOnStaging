package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/restic"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Store is a place backups go to: a bucket, or a folder in one.
type Store struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	URL      string `json:"url"`
	Region   string `json:"region"`
	KeyID    string `json:"keyId"`
	KeySaved bool   `json:"keySaved"`
	Used     int64  `json:"used"` // added up from the backups the panel knows
	secret   string
	password string
}

func (s Store) repo(folder string) wire.Repo {
	return wire.Repo{URL: "s3:" + s.URL + "/" + folder, KeyID: s.KeyID, Secret: s.secret, Region: s.Region, Password: s.password}
}

func (p *Panel) stores(ctx context.Context) ([]Store, error) {
	return rows(ctx, p.db, func(r *sql.Rows, s *Store) error {
		var secret, password []byte
		err := r.Scan(&s.ID, &s.Name, &s.Kind, &s.URL, &s.Region, &s.KeyID, &secret, &password, &s.KeySaved, &s.Used)
		if err == nil {
			s.secret, err = p.vault.open(secret, "store:"+s.URL+":secret")
		}
		if err == nil {
			s.password, err = p.vault.open(password, "store:"+s.URL+":password")
		}
		return err
	}, "SELECT id,name,kind,url,region,key_id,secret,password,key_saved,(SELECT coalesce(sum(added),0) FROM snapshots WHERE store_id=stores.id) FROM stores ORDER BY name")
}

func (p *Panel) store(ctx context.Context, id int64) (*Store, error) {
	l, err := p.stores(ctx)
	if err != nil {
		return nil, err
	}
	for i := range l {
		if l[i].ID == id {
			return &l[i], nil
		}
	}
	return nil, userErr(http.StatusNotFound, "Pick a backup destination.")
}

type storeInput struct {
	Name, Kind, Account, Region, Bucket, Folder, Endpoint, KeyID, Secret string
	Password, Code                                                       string
}

// address turns what people know about their bucket into its URL.
func (in *storeInput) address() (string, error) {
	for _, f := range []*string{&in.Name, &in.Account, &in.Region, &in.Bucket, &in.Endpoint, &in.KeyID, &in.Secret, &in.Password} {
		*f = strings.TrimSpace(*f)
	}
	in.Folder = strings.Trim(strings.TrimSpace(in.Folder), "/")
	host := ""
	switch in.Kind {
	case "r2":
		host, in.Region = in.Account+".r2.cloudflarestorage.com", "auto"
		if in.Account == "" {
			return "", userErr(400, "Enter the Cloudflare account ID.")
		}
	case "spaces":
		host = in.Region + ".digitaloceanspaces.com"
	case "s3":
		host = "s3." + in.Region + ".amazonaws.com"
	case "b2":
		host = "s3." + in.Region + ".backblazeb2.com"
	case "wasabi":
		host = "s3." + in.Region + ".wasabisys.com"
	case "other":
		u, err := url.Parse(strings.TrimSuffix(in.Endpoint, "/"))
		if err != nil || !wire.ValidURL(in.Endpoint) || u.Path != "" {
			return "", userErr(400, "The endpoint must look like https://minio.example.com.")
		}
	default:
		return "", userErr(400, "Pick a storage provider.")
	}
	base := "https://" + host
	if in.Kind == "other" {
		base = strings.TrimSuffix(in.Endpoint, "/")
	} else if in.Region == "" || !wire.ValidHost(strings.ToLower(host)) {
		return "", userErr(400, "Enter the region, such as nyc3 or eu-central-1.")
	}
	if in.Bucket == "" || strings.ContainsAny(in.Bucket, "/?# ") || strings.ContainsAny(in.Folder, "?# ") {
		return "", userErr(400, "Enter the name of the bucket.")
	}
	base += "/" + in.Bucket
	if in.Folder != "" {
		base += "/" + in.Folder
	}
	return base, nil
}

func (p *Panel) restic(ctx context.Context, r wire.Repo) (*restic.Restic, error) {
	if err := r.Validate(); err != nil {
		return nil, userErr(400, sentence(err))
	}
	bin, err := restic.Ensure(ctx, filepath.Join(p.cfg.DataDir, "bin"))
	if err != nil {
		return nil, err
	}
	cache := filepath.Join(p.cfg.DataDir, "restic-cache")
	return &restic.Restic{Bin: bin, Cache: cache, Repo: r}, os.MkdirAll(cache, 0o700)
}

func (p *Panel) handleStoreAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[storeInput](r)
	if err != nil {
		return err
	}
	if s.Role != "owner" {
		return userErr(http.StatusForbidden, "Only the owner can change this.")
	}
	addr, err := in.address()
	if err != nil {
		return err
	}
	if in.Name == "" || len(in.Name) > 60 {
		return userErr(400, "Give the destination a name of up to 60 characters.")
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	fresh := in.Password == ""
	if fresh {
		in.Password = base32id(26) + base32id(26)
	}
	st := Store{URL: addr, Region: in.Region, KeyID: in.KeyID, secret: in.Secret, password: in.Password}
	// Try it for real: this makes the folder the panel's own backups go to.
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	rs, err := p.restic(ctx, st.repo("panel"))
	if err != nil {
		return err
	}
	if err := rs.Open(ctx); err != nil {
		return userErr(http.StatusBadGateway, "The destination doesn't work: "+err.Error())
	}
	res, err := p.db.ExecContext(r.Context(), "INSERT INTO stores(name,kind,url,region,key_id,secret,password,key_saved,created_at) VALUES(?,?,?,?,?,?,?,?,?)", in.Name, in.Kind, addr, in.Region, in.KeyID,
		p.vault.seal(in.Secret, "store:"+addr+":secret"), p.vault.seal(in.Password, "store:"+addr+":password"), !fresh, now())
	if err != nil {
		return unique(err, "There is already a destination with that name.")
	}
	id, _ := res.LastInsertId()
	// The panel's own database is what makes all other backups usable.
	if _, err := p.db.Exec("INSERT INTO plans(kind,store_id,every,at_hour,keep,next_at) VALUES('panel',?,'daily',2,?,?)", id, `{"last":3,"daily":14,"weekly":8,"monthly":6}`, now()); err != nil {
		return err
	}
	p.log(r, s, "store.add", in.Name, addr)
	return reply(w, map[string]any{"id": id})
}

// handleStoreKey shows the recovery key, and notes once it has been saved.
func (p *Panel) handleStoreKey(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	in, err := decode[struct {
		Code  string
		Saved bool
	}](r)
	if err != nil {
		return err
	}
	st, err := p.store(r.Context(), id)
	if err != nil {
		return err
	}
	if s.Role != "owner" {
		return userErr(http.StatusForbidden, "Only the owner can see this.")
	}
	if in.Saved {
		_, err := p.db.ExecContext(r.Context(), "UPDATE stores SET key_saved=1 WHERE id=?", id)
		return errors.Join(err, reply(w, nil))
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	p.log(r, s, "store.key", st.Name, "recovery key shown")
	return reply(w, map[string]string{"key": st.password})
}

// --- plans

type Plan struct {
	ID       int64     `json:"id"`
	Kind     string    `json:"kind"` // app, docker, db, mail, server or panel
	AppID    int64     `json:"appId"`
	ServerID string    `json:"serverId"`
	Name     string    `json:"name"`
	StoreID  int64     `json:"storeId"`
	Store    string    `json:"store"`
	Every    string    `json:"every"`
	AtHour   int       `json:"atHour"` // UTC; for weekly plans counted from Sunday
	Keep     wire.Keep `json:"keep"`
	Paused   bool      `json:"paused"`
	Next     int64     `json:"next"`
	Last     int64     `json:"last"`
	LastOK   int64     `json:"lastOk"`
	Error    string    `json:"error"`
}

func (p *Panel) plans(ctx context.Context, where string, args ...any) ([]Plan, error) {
	return rows(ctx, p.db, func(r *sql.Rows, v *Plan) error {
		var keep string
		if err := r.Scan(&v.ID, &v.Kind, &v.AppID, &v.ServerID, &v.Name, &v.StoreID, &v.Store, &v.Every, &v.AtHour, &keep, &v.Paused, &v.Next, &v.Last, &v.LastOK, &v.Error); err != nil {
			return err
		}
		return json.Unmarshal([]byte(keep), &v.Keep)
	}, `SELECT p.id,p.kind,p.app_id,p.server_id,CASE p.kind WHEN 'app' THEN coalesce(a.name,'') WHEN 'docker' THEN coalesce(k.project,'') WHEN 'db' THEN coalesce(o.name||' on '||os.name,'') WHEN 'mail' THEN coalesce(s.name,'') WHEN 'server' THEN coalesce(s.name,'') ELSE 'This panel' END,
		p.store_id,t.name,p.every,p.at_hour,p.keep,p.paused,p.next_at,p.last_at,p.last_ok,p.last_error
		FROM plans p JOIN stores t ON t.id=p.store_id LEFT JOIN apps a ON a.id=p.app_id AND p.kind='app' LEFT JOIN docker_apps k ON k.id=p.app_id AND p.kind='docker'
		LEFT JOIN own_dbs o ON o.id=p.app_id AND p.kind='db' LEFT JOIN servers os ON os.id=o.server_id LEFT JOIN servers s ON s.id=p.server_id
		WHERE (`+where+`) AND coalesce(a.deleted_at,0)=0 AND `+inBackups(ctx, "p")+` ORDER BY 5`, args...)
}

// nextRun is the first time after t that a plan is due.
func nextRun(every string, at int, t time.Time) time.Time {
	t = t.UTC()
	switch every {
	case "hourly":
		return t.Truncate(time.Hour).Add(time.Hour)
	case "6h":
		n := t.Truncate(time.Hour)
		for n = n.Add(time.Hour); n.Hour()%6 != at%6; n = n.Add(time.Hour) {
		}
		return n
	}
	n := time.Date(t.Year(), t.Month(), t.Day(), at%24, 0, 0, 0, time.UTC)
	for !n.After(t) || every == "weekly" && int(n.Weekday()) != at/24 {
		n = n.AddDate(0, 0, 1)
	}
	return n
}

func (p *Panel) handlePlanSave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[Plan](r)
	if err != nil {
		return err
	}
	name := "This panel"
	switch in.Kind {
	case "app":
		a, err := p.app(r.Context(), in.AppID)
		if err != nil {
			return err
		}
		name, in.ServerID = a.Name, ""
	case "docker":
		a, err := p.dockerApp(r.Context(), in.AppID)
		if err != nil {
			return err
		}
		name, in.ServerID = a.Project, ""
	case "db":
		d, err := p.ownDB(r.Context(), in.AppID)
		if err != nil {
			return err
		}
		sv, err := p.server(noLimit(r.Context()), d.ServerID)
		if err != nil {
			return err
		}
		if err := p.manageable(sv); err != nil {
			return err
		}
		name, in.ServerID = d.label(), ""
	case "mail":
		sv, err := p.server(r.Context(), in.ServerID)
		if err != nil {
			return err
		}
		name, in.AppID = "Mail on "+sv.Name, 0
	case "server":
		sv, err := p.server(r.Context(), in.ServerID)
		if err != nil {
			return err
		}
		if err := p.manageable(sv); err != nil {
			return err
		}
		name, in.AppID = "Settings of "+sv.Name, 0
	case "panel":
		in.AppID, in.ServerID = 0, ""
	default:
		return userErr(400, "Pick what to back up.")
	}
	if _, err := p.store(r.Context(), in.StoreID); err != nil {
		return err
	}
	top := map[string]int{"hourly": 0, "6h": 5, "daily": 23, "weekly": 167}
	if m, ok := top[in.Every]; !ok || in.AtHour < 0 || in.AtHour > m {
		return userErr(400, "Pick how often to back up.")
	}
	k := in.Keep
	if k.Last < 1 || min(k.Daily, k.Weekly, k.Monthly) < 0 || max(k.Last, k.Daily, k.Weekly, k.Monthly) > 1000 {
		return userErr(400, "Keep at least the latest backup, and at most 1000 of a kind.")
	}
	keep, _ := json.Marshal(k)
	if _, err := p.db.ExecContext(r.Context(), `INSERT INTO plans(kind,app_id,server_id,store_id,every,at_hour,keep,paused,next_at) VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT DO UPDATE SET every=excluded.every,at_hour=excluded.at_hour,keep=excluded.keep,paused=excluded.paused,next_at=excluded.next_at`,
		in.Kind, in.AppID, in.ServerID, in.StoreID, in.Every, in.AtHour, string(keep), in.Paused, nextRun(in.Every, in.AtHour, time.Now()).Unix()); err != nil {
		return err
	}
	p.log(r, s, "plan.save", name, in.Every)
	return reply(w, nil)
}

// runPlans starts what is due. A plan is booked an hour ahead while it runs, so
// one that a restart cut off is tried again.
func (p *Panel) runPlans(ctx context.Context) error {
	due, err := p.plans(ctx, "p.paused=0 AND p.next_at<=?", now())
	if err != nil {
		return err
	}
	for _, v := range due {
		if v.Kind == "app" && p.busy(ctx, v.AppID) != nil {
			continue
		}
		if _, err := p.db.ExecContext(ctx, "UPDATE plans SET next_at=? WHERE id=?", now()+3660, v.ID); err != nil {
			return err
		}
		if _, err := p.startBackup(ctx, v, "Schedule"); err != nil {
			return err
		}
	}
	return nil
}

// startBackup runs a plan now. A plan without an ID is a single backup.
func (p *Panel) startBackup(ctx context.Context, v Plan, who string) (*Job, error) {
	server, app := v.ServerID, int64(0)
	title := "Back up mail on " + v.Name
	switch v.Kind {
	case "app":
		a, err := p.app(ctx, v.AppID)
		if err != nil {
			return nil, err
		}
		server, app, title = a.ServerID, a.ID, "Back up "+a.Name
	case "docker":
		a, err := p.dockerApp(ctx, v.AppID)
		if err != nil {
			return nil, err
		}
		server, title = a.ServerID, "Back up "+a.Project+" on "+a.Server
	case "db":
		d, err := p.ownDB(ctx, v.AppID)
		if err != nil {
			return nil, err
		}
		server, title = d.ServerID, "Back up "+d.label()
	case "server":
		title = "Back up the settings of " + v.Name
	case "panel":
		title = "Back up this panel"
	}
	why := "schedule"
	if who != "Schedule" {
		why = "by hand"
	}
	return p.start(Job{Kind: "backup", Title: title, AppID: app, ServerID: server, By: who}, func(ctx context.Context, out func(wire.Progress)) error {
		err := p.backup(ctx, v.Kind, v.AppID, v.ServerID, v.StoreID, v.Keep, why, out)
		if v.ID == 0 || p.ctx.Err() != nil {
			return err
		}
		next, msg := nextRun(v.Every, v.AtHour, time.Now()).Unix(), ""
		if err != nil {
			msg, next = err.Error(), min(next, now()+1800)
		}
		_, e := p.db.Exec("UPDATE plans SET next_at=?,last_at=?,last_ok=iif(?='',?,last_ok),last_error=? WHERE id=?", next, now(), msg, now(), msg, v.ID)
		return errors.Join(err, e)
	})
}

func (p *Panel) handleBackupNow(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[Plan](r)
	if err != nil {
		return err
	}
	v := Plan{Kind: in.Kind, AppID: in.AppID, ServerID: in.ServerID, StoreID: in.StoreID}
	if in.ID != 0 {
		l, err := p.plans(r.Context(), "p.id=?", in.ID)
		if err != nil {
			return err
		}
		if len(l) == 0 {
			return errNotFound
		}
		v = l[0]
	}
	switch v.Kind {
	case "app":
		if err := p.busy(r.Context(), v.AppID); err != nil {
			return err
		}
	case "docker":
		a, err := p.dockerApp(r.Context(), v.AppID)
		if err != nil {
			return err
		}
		if sv, err := p.server(noLimit(r.Context()), a.ServerID); err != nil {
			return err
		} else if err := p.manageable(sv); err != nil {
			return err
		}
	case "db":
		d, err := p.ownDB(r.Context(), v.AppID)
		if err != nil {
			return err
		}
		if sv, err := p.server(noLimit(r.Context()), d.ServerID); err != nil {
			return err
		} else if err := p.manageable(sv); err != nil {
			return err
		}
	case "mail", "server":
		sv, err := p.server(r.Context(), v.ServerID)
		if err != nil {
			return err
		}
		if err := p.manageable(sv); err != nil {
			return err
		}
		v.Name = sv.Name
	case "panel":
	default:
		return userErr(400, "Pick what to back up.")
	}
	job, err := p.startBackup(r.Context(), v, s.Name)
	if err != nil {
		return err
	}
	p.log(r, s, "backup.run", strings.TrimPrefix(job.Title, "Back up "), "")
	return reply(w, job)
}

// --- making backups

// Point is one backup that can be restored.
type Point struct {
	ID       int64  `json:"id"`
	StoreID  int64  `json:"storeId"`
	Store    string `json:"store"`
	Snapshot string `json:"snapshot"`
	Kind     string `json:"kind"`
	AppID    int64  `json:"appId"`
	ServerID string `json:"serverId"`
	Name     string `json:"name"`
	Why      string `json:"why"`
	At       int64  `json:"at"`
	Bytes    int64  `json:"bytes"`
	Added    int64  `json:"added"`
	Detail   detail `json:"detail"`
	Env      bool   `json:"env"` // the app's env vars are kept with it
	folder   string
}

// detail is what is needed to bring an app back after it was forgotten here.
type detail struct {
	Spec        *wire.AppSpec      `json:"spec,omitempty"`
	DBs         []pointDB          `json:"dbs,omitempty"`
	Environment string             `json:"environment,omitempty"`
	Live        string             `json:"live,omitempty"`
	URL         string             `json:"url,omitempty"`
	Boxes       []string           `json:"boxes,omitempty"`
	Docker      *wire.DockerDetail `json:"docker,omitempty"`
	Own         *ownDetail         `json:"own,omitempty"`
}

type ownDetail struct {
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

type pointDB struct {
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	Cluster string `json:"cluster"`
}

func (p *Panel) points(ctx context.Context, where string, args ...any) ([]Point, error) {
	return rows(ctx, p.db, func(r *sql.Rows, v *Point) error {
		var d string
		if err := r.Scan(&v.ID, &v.StoreID, &v.Store, &v.Snapshot, &v.Kind, &v.AppID, &v.ServerID, &v.folder, &v.Name, &d, &v.Why, &v.At, &v.Bytes, &v.Added, &v.Env); err != nil {
			return err
		}
		return json.Unmarshal([]byte(d), &v.Detail)
	}, `SELECT s.id,s.store_id,t.name,s.snapshot,s.kind,s.app_id,s.server_id,s.folder,s.name,s.detail,s.why,s.at,s.bytes,s.added,s.env IS NOT NULL
		FROM snapshots s JOIN stores t ON t.id=s.store_id WHERE (`+where+`) AND `+inBackups(ctx, "s")+` ORDER BY s.at DESC, s.id DESC LIMIT 1000`, args...)
}

func (p *Panel) point(ctx context.Context, id int64) (*Point, *Store, error) {
	l, err := p.points(ctx, "s.id=?", id)
	if err != nil {
		return nil, nil, err
	}
	if len(l) == 0 {
		return nil, nil, errNotFound
	}
	st, err := p.store(ctx, l[0].StoreID)
	return &l[0], st, err
}

func (p *Panel) lastBackup(ctx context.Context, app int64) (*Point, error) {
	l, err := p.points(ctx, "s.kind='app' AND s.app_id=?", app)
	if err != nil || len(l) == 0 {
		return nil, err
	}
	return &l[0], nil
}

func (p *Panel) handleBackups(w http.ResponseWriter, r *http.Request, s *session) error {
	ctx := r.Context()
	stores, err := p.stores(ctx)
	if err != nil {
		return err
	}
	plans, err := p.plans(ctx, "1=1")
	if err != nil {
		return err
	}
	where, args := "1=1", []any{}
	if app := r.URL.Query().Get("app"); app != "" {
		where, args = "s.kind='app' AND s.app_id=?", []any{targetID(app)}
	}
	if app := r.URL.Query().Get("docker"); app != "" {
		where, args = "s.kind='docker' AND s.app_id=?", []any{targetID(app)}
	}
	if db := r.URL.Query().Get("db"); db != "" {
		where, args = "s.kind='db' AND s.app_id=?", []any{targetID(db)}
	}
	if engine := r.URL.Query().Get("engine"); engine != "" { // what can go into a kind of database
		where, args = "s.kind='db' AND json_extract(s.detail,'$.own.engine')=?", []any{engine}
	}
	points, err := p.points(ctx, where, args...)
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"stores": stores, "plans": plans, "points": points})
}

// turn waits until no other backup runs on a server.
func (p *Panel) turn(ctx context.Context, server string) (func(), error) {
	v, _ := p.turns.LoadOrStore(server, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func folderOf(a *App) string { return fmt.Sprintf("app-%s-%d", a.Name, a.Created) }

func (p *Panel) backup(ctx context.Context, kind string, app int64, server string, store int64, keep wire.Keep, why string, out func(wire.Progress)) error {
	st, err := p.store(ctx, store)
	if err != nil {
		return err
	}
	var res wire.BackupResult
	var d detail
	var env any // []byte, or nothing
	folder, name := "panel", "This panel"
	switch kind {
	case "app":
		a, err := p.app(ctx, app)
		if err != nil {
			return err
		}
		server, name, folder = a.ServerID, a.Name, folderOf(a)
		done, err := p.turn(ctx, server)
		if err != nil {
			return err
		}
		defer done()
		if env, err = p.sealPointEnv(ctx, a); err != nil {
			return err
		}
		dbs, err := p.databases(ctx, a.ID)
		if err != nil {
			return err
		}
		req := wire.BackupRun{Repo: st.repo(folder), Spec: a.Spec, Keep: keep, DBs: []wire.Database{}}
		d = detail{Spec: &a.Spec, Environment: a.Environment, Live: a.Live}
		for _, b := range dbs {
			req.DBs = append(req.DBs, b.wire())
			d.DBs = append(d.DBs, pointDB{b.Name, b.Engine, b.Cluster})
		}
		if ds, err := p.domains(ctx, "d.app_id=? AND d.status='active'", a.ID); err == nil && len(ds) > 0 {
			d.URL = siteURL(&domainInput{Host: ds[0].Host, DNS: ds[0].DNS})
		}
		if err := p.call(ctx, server, wire.OpBackupRun, req, &res, progress(out)); err != nil {
			return err
		}
	case "docker":
		a, got, err := p.backupDocker(ctx, app, st, keep, out)
		if err != nil {
			return err
		}
		server, name, folder = a.ServerID, a.Project, dockerFolder(a)
		res, d.Docker = got.BackupResult, &got.Detail
	case "db":
		o, got, err := p.backupOwn(ctx, app, st, keep, out)
		if err != nil {
			return err
		}
		server, name, folder = o.ServerID, o.label(), o.folder()
		res, d.Own = got.BackupResult, &ownDetail{o.Name, got.Engine, got.Version}
	case "mail":
		sv, err := p.server(ctx, server)
		if err != nil {
			return err
		}
		name, folder = "Mail on "+sv.Name, "mail-"+server
		done, err := p.turn(ctx, server)
		if err != nil {
			return err
		}
		defer done()
		m, err := p.mailServer(ctx, server)
		if err != nil {
			return err
		}
		for _, b := range m.Boxes {
			d.Boxes = append(d.Boxes, b.Address)
		}
		if err := p.call(ctx, server, wire.OpMailBackup, wire.MailBackup{Repo: st.repo(folder), Keep: keep}, &res, progress(out)); err != nil {
			return err
		}
	case "server":
		sv, err := p.server(ctx, server)
		if err != nil {
			return err
		}
		name, folder = "Settings of "+sv.Name, "config-"+server
		done, err := p.turn(ctx, server)
		if err != nil {
			return err
		}
		defer done()
		if err := p.call(ctx, server, wire.OpConfigBackup, wire.ConfigBackup{Repo: st.repo(folder), Keep: keep}, &res, progress(out)); err != nil {
			return err
		}
	case "panel":
		done, err := p.turn(ctx, "")
		if err != nil {
			return err
		}
		defer done()
		if err := step(out, "Upload", func(line func(string)) error { return p.backupSelf(ctx, st.repo(folder), keep, &res, line) }); err != nil {
			return err
		}
	}
	b, _ := json.Marshal(d)
	if _, err := p.db.Exec("INSERT INTO snapshots(store_id,snapshot,kind,app_id,server_id,folder,name,detail,why,at,bytes,added,env) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		st.ID, res.New.ID, kind, app, server, folder, name, string(b), why, now(), res.New.Bytes, res.New.Added, env); err != nil {
		return err
	}
	if len(res.Left) > 0 {
		left, _ := json.Marshal(res.Left)
		if _, err := p.db.Exec("DELETE FROM snapshots WHERE store_id=? AND folder=? AND snapshot NOT IN (SELECT value FROM json_each(?))", st.ID, folder, string(left)); err != nil {
			return err
		}
	}
	p.bus.publish("backup", app)
	return nil
}

// backupSelf stores the panel's database and keys. The master key is in there
// too, so the recovery key alone is enough to bring everything back.
func (p *Panel) backupSelf(ctx context.Context, repo wire.Repo, keep wire.Keep, res *wire.BackupResult, line func(string)) error {
	rs, err := p.restic(ctx, repo)
	if err != nil {
		return err
	}
	if err := rs.Open(ctx); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(p.cfg.DataDir, "backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := p.db.ExecContext(ctx, "VACUUM INTO ?", filepath.Join(dir, "panel.db")); err != nil {
		return err
	}
	if err := os.CopyFS(filepath.Join(dir, "pki"), os.DirFS(filepath.Join(p.cfg.DataDir, "pki"))); err != nil {
		return err
	}
	key, err := os.ReadFile(masterKeyFile(p.cfg.DataDir))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "master.key"), key, 0o600); err != nil {
		return err
	}
	snap, err := rs.Backup(ctx, "iwos", "panel", []string{dir}, nil, line)
	if err != nil {
		return err
	}
	res.New = *snap
	if left, err := rs.Prune(ctx, "panel", keep); err != nil {
		line("Warning: old backups weren't cleared: " + err.Error())
	} else {
		res.Left = left
	}
	return nil
}

// safetyBackup makes a backup before something that can't be undone. It goes
// where the app's last one went.
func (p *Panel) safetyBackup(ctx context.Context, a *App, why string, out func(wire.Progress)) error {
	last, err := p.lastBackup(ctx, a.ID)
	if err != nil {
		return err
	}
	var store int64
	if last != nil {
		store = last.StoreID
	} else if l, err := p.stores(ctx); err != nil {
		return err
	} else if len(l) == 0 {
		return userErr(http.StatusConflict, "Add a backup destination first, so there is a way back.")
	} else {
		store = l[0].ID
	}
	return p.backup(ctx, "app", a.ID, "", store, wire.Keep{}, why, out)
}

// --- restoring

func (p *Panel) handleBackupCopy(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	pt, st, err := p.point(r.Context(), id)
	if err != nil {
		return err
	}
	in, err := decode[appInput](r)
	if err != nil {
		return err
	}
	if pt.Kind != "app" || pt.Detail.Spec == nil {
		return userErr(400, "Only backups of apps can be restored as a copy.")
	}
	in.Spec = *pt.Detail.Spec
	if in.Spec.Kind == wire.KindWordPress && in.Domain == nil {
		return userErr(400, "A copy of a WordPress site needs an address of its own.")
	}
	if in.Domain != nil && !wire.ValidHost(cleanHost(in.Domain.Host)) {
		return userErr(400, "That isn't a valid domain name.")
	}
	a, err := p.createApp(r.Context(), &in)
	if err != nil {
		return err
	}
	p.log(r, s, "backup.copy", a.Name, fmt.Sprintf("from %s of %s", pt.Name, time.Unix(pt.At, 0).UTC().Format("2 Jan 2006 15:04")))
	ip := clientIP(r)
	job, err := p.start(Job{Kind: "restore-backup", Title: "Restore " + pt.Name + " as " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if err := p.prepare(ctx, a, out); err != nil {
				return err
			}
			// The copy starts with the env vars of the backup. An older backup has
			// none, so then with the original's own, if that still exists.
			own, err := p.pointEnv(ctx, pt)
			if err != nil {
				return err
			}
			if own == nil && pt.AppID != 0 {
				if from, err := p.app(ctx, pt.AppID); err == nil {
					if own, _, err = p.readVars(ctx, p.db, from.scope()); err != nil {
						return err
					}
				}
			}
			if _, err := p.editEnv(ctx, s.Name, ip, a.scope(), false, "env.save", func(m map[string]storedVar) error {
				for k, v := range own {
					if !slices.Contains(dbKeys, k) {
						m[k] = v
					}
				}
				return nil
			}); err != nil {
				return err
			}
			for _, d := range pt.Detail.DBs {
				cluster := d.Cluster
				if d.Engine == "mysql" {
					cluster = "" // a copy doesn't belong in a live cluster
				}
				if err := p.addDatabase(ctx, a, cluster, s.Name, ip, false, out); err != nil {
					return err
				}
			}
			to := ""
			if in.Domain != nil {
				to = siteURL(in.Domain)
			}
			if err := p.restoreInto(ctx, a, pt, st, true, true, to, out); err != nil {
				return err
			}
			if in.Domain == nil {
				return nil
			}
			d := *in.Domain
			d.Kind, d.AppID = "app", a.ID
			id, err := p.addDomain(ctx, d)
			if err != nil {
				return err
			}
			return p.setupDomain(ctx, id, out)
		})
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"id": a.ID, "job": job})
}

func (p *Panel) restoreInto(ctx context.Context, a *App, pt *Point, st *Store, files, data bool, to string, out func(wire.Progress)) error {
	dbs, err := p.databases(ctx, a.ID)
	if err != nil {
		return err
	}
	if data && len(dbs) != len(pt.Detail.DBs) {
		return userErr(http.StatusConflict, "The app and the backup don't have the same number of databases. Restore the files only, or restore as a copy.")
	}
	env, err := p.effectiveEnv(ctx, a)
	if err != nil {
		return err
	}
	req := wire.Restore{Repo: st.repo(pt.folder), Snapshot: pt.Snapshot, From: pt.Detail.Spec.Name, FromDBs: []string{}, Spec: a.Spec, Env: env, Files: files, Data: data, DBs: []wire.Database{}, URL: to}
	if data {
		for i, d := range dbs {
			req.DBs, req.FromDBs = append(req.DBs, d.wire()), append(req.FromDBs, pt.Detail.DBs[i].Name)
		}
	}
	var info wire.ReleaseInfo
	if err := p.call(ctx, a.ServerID, wire.OpBackupRestore, req, &info, progress(out)); err != nil {
		return err
	}
	return p.nowLive(a.ID, info.Release)
}

// restoreTarget reads "backup:what", where what is all, files or data.
func (p *Panel) restoreTarget(ctx context.Context, target string) (*Point, *Store, *App, bool, bool, error) {
	id, what, _ := strings.Cut(target, ":")
	fail := func(err error) (*Point, *Store, *App, bool, bool, error) { return nil, nil, nil, false, false, err }
	pt, st, err := p.point(ctx, targetID(id))
	if err != nil {
		return fail(err)
	}
	if pt.Kind != "app" || pt.AppID == 0 || what != "all" && what != "files" && what != "data" {
		return fail(errNotFound)
	}
	a, err := p.app(ctx, pt.AppID)
	return pt, st, a, what != "data", what != "files", err
}

func when(at int64) string { return time.Unix(at, 0).UTC().Format("2 Jan 2006 15:04") + " UTC" }

func previewBackupRestore(p *Panel, ctx context.Context, target string) (*Preview, error) {
	pt, _, a, files, data, err := p.restoreTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Restore " + a.Name, Type: a.Name, Verb: "Restore over the live app", TwoFA: true, Goes: []string{}}
	if a.Deleted != 0 {
		pv.Block = a.Name + " is in the trash. Restore it from there first, or restore this backup as a copy."
		return pv, nil
	}
	if files {
		pv.Goes = append(pv.Goes, "The files of "+a.Name+" as they are now, replaced by those of "+when(pt.At))
	}
	if data && len(pt.Detail.DBs) > 0 {
		pv.Goes = append(pv.Goes, "Everything in its database since then: "+pt.Detail.DBs[0].Name)
	}
	pv.Notes = []string{"A fresh backup is made first; if that fails, nothing changes.", "The site can be down for a moment while the database loads.", "Env vars stay as they are now. They can be restored on their own."}
	return pv, nil
}

func runBackupRestore(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	pt, st, a, files, data, err := p.restoreTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.busy(ctx, a.ID); err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "restore-backup", Title: "Restore " + a.Name + " to " + when(pt.At), AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if err := p.safetyBackup(ctx, a, "before a restore", out); err != nil {
				return err
			}
			return p.restoreInto(ctx, a, pt, st, files, data && len(pt.Detail.DBs) > 0, "", out)
		})
}

// handleBackupRecover brings an app from a destroyed server up on another one.
func (p *Panel) handleBackupRecover(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ ServerID string }](r)
	if err != nil {
		return err
	}
	pt, st, err := p.point(r.Context(), id)
	if err != nil {
		return err
	}
	if pt.Kind != "app" || pt.AppID == 0 {
		return userErr(400, "Restore this backup as a copy instead.")
	}
	a, err := p.app(r.Context(), pt.AppID)
	if err != nil {
		return err
	}
	old, err := p.server(noLimit(r.Context()), a.ServerID)
	if err != nil {
		return err
	}
	if old.Destroyed == 0 {
		return userErr(http.StatusConflict, a.Name+" still has its server. To move it, restore this backup as a copy on the other server.")
	}
	sv, err := p.server(r.Context(), in.ServerID)
	if err != nil {
		return userErr(400, "Pick a server.")
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	tx, err := p.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if a.Spec.Port, err = nextPort(tx, sv.ID); err != nil {
		return err
	}
	a.ServerID, a.Server = sv.ID, sv.Name
	spec, _ := json.Marshal(a.Spec)
	if _, err := tx.Exec("UPDATE apps SET server_id=?,port=?,spec=? WHERE id=?", sv.ID, a.Spec.Port, string(spec), a.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE domains SET server_id=?,status='pending' WHERE app_id=?", sv.ID, a.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.log(r, s, "backup.recover", a.Name, "on "+sv.Name)
	job, err := p.start(Job{Kind: "restore-backup", Title: "Recover " + a.Name + " on " + sv.Name, AppID: a.ID, ServerID: sv.ID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error { return p.recoverApp(ctx, a, sv, pt, st, out) })
	if err != nil {
		return err
	}
	return reply(w, job)
}

func (p *Panel) recoverApp(ctx context.Context, a *App, sv *Server, pt *Point, st *Store, out func(wire.Progress)) error {
	if err := p.prepare(ctx, a, out); err != nil {
		return err
	}
	dbs, err := p.databases(ctx, a.ID)
	if err != nil {
		return err
	}
	for _, d := range dbs {
		if d.Cluster != "" { // its data was never on the lost server
			c, err := p.doClient(ctx)
			if err != nil {
				return err
			}
			if err := step(out, "Database", func(line func(string)) error {
				return p.trustServer(ctx, c, "/v2/databases/"+d.Cluster, sv, line)
			}); err != nil {
				return err
			}
			continue
		}
		if err := p.ensureStack(ctx, sv.ID, wire.Stack{MariaDB: true}, out); err != nil {
			return err
		}
		if err := p.within(ctx, wait3, sv.ID, wire.OpDBCreate, wire.AppDB{App: a.Name, Database: d.wire()}, nil); err != nil {
			return err
		}
	}
	data := slices.ContainsFunc(dbs, func(d AppDatabase) bool { return d.Cluster == "" })
	if err := p.restoreInto(ctx, a, pt, st, true, data, "", out); err != nil {
		return err
	}
	ds, err := p.domains(ctx, "d.app_id=?", a.ID)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if err := p.setupDomain(ctx, d.ID, out); err != nil {
			return err
		}
	}
	return nil
}

// anyServer finds one that can read a backup: the app's own, or any other.
func (p *Panel) anyServer(ctx context.Context, prefer string) (string, error) {
	l, err := p.servers(noLimit(ctx), "")
	if err != nil {
		return "", err
	}
	best := ""
	for _, s := range l {
		if s.Online && p.manageable(&s) == nil && (best == "" || s.ID == prefer) {
			best = s.ID
		}
	}
	if best == "" {
		return "", userErr(http.StatusConflict, "This needs a server that is online.")
	}
	return best, nil
}

func (p *Panel) handleBackupDownload(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	pt, st, err := p.point(r.Context(), id)
	if err != nil {
		return err
	}
	part := r.URL.Query().Get("part")
	name := fmt.Sprintf("%s-%s", pt.Name, time.Unix(pt.At, 0).UTC().Format("2006-01-02-1504"))
	req := wire.BackupDump{SnapshotRef: wire.SnapshotRef{Repo: st.repo(pt.folder), Snapshot: pt.Snapshot}}
	switch {
	case pt.Kind == "app":
		req.App = pt.Detail.Spec.Name
	case pt.Kind == "db" && pt.Detail.Own != nil && s.canDestroy():
		req.Own, req.DB, part = true, pt.Detail.Own.Engine, "files"
	case pt.Kind != "server" && pt.Kind != "docker":
		return userErr(400, "Only backups of apps and of server settings can be downloaded.")
	case !s.canDestroy():
		return userErr(http.StatusForbidden, "Only owners and admins can do this. This backup holds keys and passwords.")
	}
	if req.Own && req.DB != "mongo" {
		name += ".sql"
	} else if part == "files" {
		name += ".zip"
	} else {
		if !slices.ContainsFunc(pt.Detail.DBs, func(d pointDB) bool { return d.Name == part }) {
			return errNotFound
		}
		req.DB, name = part, name+".sql"
	}
	sv, err := p.anyServer(r.Context(), pt.ServerID)
	if err != nil {
		return err
	}
	p.log(r, s, "backup.download", pt.Name, part+" of "+when(pt.At))
	return p.streamFile(w, r, name, sv, wire.OpBackupDump, req)
}

func previewBackupDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	pt, _, err := p.point(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Delete a backup of " + pt.Name, Type: pt.Name, Verb: "Delete backup", TwoFA: true,
		Goes: []string{fmt.Sprintf("The backup of %s from %s, in %s", pt.Name, when(pt.At), pt.Store)}, Notes: []string{"This can't be undone."}}
	n := 0
	if err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM snapshots WHERE store_id=? AND folder=?", pt.StoreID, pt.folder).Scan(&n); err != nil {
		return nil, err
	}
	if n == 1 {
		pv.Notes = append(pv.Notes, "It is the only backup of "+pt.Name+" there.")
	} else {
		pv.Notes = append(pv.Notes, fmt.Sprintf("%d other backups of it stay.", n-1))
	}
	return pv, nil
}

func runBackupDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	pt, st, err := p.point(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "backup", Title: "Delete a backup of " + pt.Name, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return step(out, "Delete", func(func(string)) error {
			rs, err := p.restic(ctx, st.repo(pt.folder))
			if err != nil {
				return err
			}
			if err := rs.Forget(ctx, pt.Snapshot); err != nil {
				return err
			}
			_, err = p.db.Exec("DELETE FROM snapshots WHERE id=?", pt.ID)
			p.bus.publish("backup", pt.AppID)
			return err
		})
	})
}

func previewStoreRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	st, err := p.store(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Disconnect " + st.Name, Type: st.Name, Verb: "Disconnect", TwoFA: true}
	plans, err := p.plans(ctx, "p.store_id=? AND p.kind<>'panel'", st.ID)
	if err != nil {
		return nil, err
	}
	if len(plans) > 0 {
		pv.Block = fmt.Sprintf("%d backup schedules still use %s. Delete those first.", len(plans), st.Name)
		return pv, nil
	}
	n := 0
	if err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM snapshots WHERE store_id=?", st.ID).Scan(&n); err != nil {
		return nil, err
	}
	pv.Goes = []string{"The login for " + st.URL, "Its recovery key, which is needed to read the backups", strconv.Itoa(n) + " backups disappear from the panel's list"}
	pv.Notes = []string{"Nothing in the bucket itself is deleted.", "Without the recovery key those backups can never be read again. Save it first."}
	return pv, nil
}

func runStoreRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, q := range []string{"DELETE FROM snapshots WHERE store_id=?", "DELETE FROM plans WHERE store_id=?", "DELETE FROM stores WHERE id=?"} {
		if _, err := tx.Exec(q, target); err != nil {
			return nil, err
		}
	}
	return nil, tx.Commit()
}

func previewPlanDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	l, err := p.plans(ctx, "p.id=?", targetID(target))
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &Preview{Title: "Stop backing up " + l[0].Name, Type: l[0].Name, Verb: "Delete schedule", Goes: []string{"The " + l[0].Every + " backups of " + l[0].Name + " to " + l[0].Store},
		Notes: []string{"Backups that exist stay, and are no longer cleared by age."}}, nil
}

func runPlanDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	_, err := p.db.ExecContext(ctx, "DELETE FROM plans WHERE id=?", target)
	return nil, err
}

// boxTarget reads "backup:address".
func (p *Panel) boxTarget(ctx context.Context, target string) (*Point, *Store, string, string, error) {
	id, address, _ := strings.Cut(target, ":")
	pt, st, err := p.point(ctx, targetID(id))
	if err != nil {
		return nil, nil, "", "", err
	}
	if pt.Kind != "mail" || !slices.Contains(pt.Detail.Boxes, address) {
		return nil, nil, "", "", userErr(400, "That mailbox isn't in this backup.")
	}
	var server string
	if err := p.db.QueryRowContext(ctx, "SELECT server_id FROM mailboxes WHERE address=?", address).Scan(&server); err != nil {
		return nil, nil, "", "", userErr(http.StatusConflict, "Add the mailbox "+address+" first, then restore its mail.")
	}
	return pt, st, address, server, nil
}

func previewBoxRestore(p *Panel, ctx context.Context, target string) (*Preview, error) {
	pt, _, address, _, err := p.boxTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return &Preview{Title: "Restore the mail of " + address, Type: address, Verb: "Restore mailbox", TwoFA: true,
		Goes:  []string{"The mail in " + address + " as it is now, replaced by that of " + when(pt.At)},
		Notes: []string{"The present mail goes to the server's trash for 7 days, so messages that came in since then can still be found there."}}, nil
}

func runBoxRestore(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	pt, st, address, server, err := p.boxTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "restore-backup", Title: "Restore the mail of " + address, ServerID: server, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return p.call(ctx, server, wire.OpMailRestore, wire.MailRestore{Repo: st.repo(pt.folder), Snapshot: pt.Snapshot, Address: address}, nil, progress(out))
	})
}
