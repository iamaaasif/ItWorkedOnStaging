package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Docker apps live on their server: compose file, .env, versions and all. The
// panel keeps only how to deploy them, and reads the rest when someone looks.

type DockerApp struct {
	ID          int64           `json:"id"`
	ServerID    string          `json:"serverId"`
	Server      string          `json:"server"`
	Project     string          `json:"project"`
	ProductID   int64           `json:"productId"`
	Product     string          `json:"product"`
	Environment string          `json:"environment"`
	Spec        wire.DockerSpec `json:"spec"`
	created     int64
}

func (p *Panel) dockerApps(ctx context.Context, where string, args ...any) ([]DockerApp, error) {
	return rows(ctx, p.db, func(r *sql.Rows, d *DockerApp) error {
		var spec string
		if err := r.Scan(&d.ID, &d.ServerID, &d.Server, &d.Project, &d.ProductID, &d.Product, &d.Environment, &spec, &d.created); err != nil {
			return err
		}
		return json.Unmarshal([]byte(spec), &d.Spec)
	}, `SELECT k.id,k.server_id,s.name,k.project,k.product_id,coalesce(p.name,''),k.environment,k.spec,k.created_at
		FROM docker_apps k JOIN servers s ON s.id=k.server_id LEFT JOIN products p ON p.id=k.product_id WHERE (`+where+`) AND `+inReach(ctx, "k.server_id", "k.product_id")+` ORDER BY k.project, s.name`, args...)
}

func (p *Panel) dockerApp(ctx context.Context, id int64) (*DockerApp, error) {
	l, err := p.dockerApps(ctx, "k.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &l[0], nil
}

// dockerOn finds an app by its place. Its settings may not have been saved yet.
func (p *Panel) dockerOn(ctx context.Context, server, project string) (*DockerApp, error) {
	l, err := p.dockerApps(ctx, "k.server_id=? AND k.project=?", server, project)
	if err != nil || len(l) == 0 {
		return nil, err
	}
	return &l[0], nil
}

func refTo(a *DockerApp, project string) wire.DockerRef {
	if a != nil {
		return a.Spec.DockerRef
	}
	return wire.DockerRef{Project: project}
}

// dockerTarget reads the server and app from the address. With change set, the
// server must allow changes.
func (p *Panel) dockerTarget(ctx context.Context, server, project string, change bool) (*Server, *DockerApp, error) {
	a, err := p.dockerOn(ctx, server, project)
	if err != nil {
		return nil, nil, err
	}
	if a != nil { // then they may see it, with or without the rest of the server
		ctx = noLimit(ctx)
	}
	sv, err := p.server(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	if change {
		if err := p.manageable(sv); err != nil {
			return nil, nil, err
		}
	}
	return sv, a, nil
}

// dockerSpec is the saved settings, or what the agent makes of the app.
func (p *Panel) dockerSpec(ctx context.Context, sv *Server, a *DockerApp, project string) (wire.DockerSpec, error) {
	if a != nil {
		return a.Spec, nil
	}
	var info wire.DockerInfo
	if err := p.quick(ctx, sv.ID, wire.OpDockerInfo, wire.DockerRef{Project: project}, &info); err != nil {
		return wire.DockerSpec{}, err
	}
	if info.Problem != "" {
		return info.Suggest, userErr(http.StatusConflict, sentence(fmt.Errorf("%s", info.Problem)))
	}
	return info.Suggest, nil
}

func admins(s *session) error {
	if !s.canDestroy() {
		return userErr(http.StatusForbidden, "Only owners and admins can do this.")
	}
	return nil
}

func (p *Panel) handleDockerAll(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.dockerApps(r.Context(), "1=1")
	if err != nil {
		return err
	}
	return reply(w, l)
}

func (p *Panel) handleDocker(w http.ResponseWriter, r *http.Request, s *session) error {
	var l wire.DockerList
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpDockerList, nil, &l); err != nil {
		return err
	}
	saved, err := p.dockerApps(r.Context(), "k.server_id=?", r.PathValue("sid"))
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"list": l, "saved": saved})
}

func (p *Panel) handleDockerApp(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, a, err := p.dockerTarget(r.Context(), r.PathValue("sid"), r.PathValue("project"), false)
	if err != nil {
		return err
	}
	var info wire.DockerInfo
	if err := p.quick(r.Context(), sv.ID, wire.OpDockerInfo, refTo(a, r.PathValue("project")), &info); err != nil {
		return err
	}
	return reply(w, map[string]any{"info": info, "app": a, "server": sv})
}

type dockerSettings struct {
	ProductID   int64           `json:"productId"`
	Environment string          `json:"environment"`
	Spec        wire.DockerSpec `json:"spec"`
}

func (p *Panel) checkDocker(ctx context.Context, in *dockerSettings) error {
	if in.Environment != "production" && in.Environment != "staging" {
		return userErr(400, "Pick production or staging.")
	}
	if in.ProductID != 0 {
		if _, err := p.product(ctx, in.ProductID); err != nil {
			return userErr(400, "Pick a product.")
		}
	}
	if in.Spec.Vars == nil {
		in.Spec.Vars = []wire.EnvVar{}
	}
	if err := in.Spec.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	return nil
}

func (p *Panel) saveDocker(ctx context.Context, server string, in dockerSettings) (int64, error) {
	spec, _ := json.Marshal(in.Spec)
	var id int64
	err := p.db.QueryRowContext(ctx, `INSERT INTO docker_apps(server_id,project,product_id,environment,spec,created_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(server_id,project) DO UPDATE SET product_id=excluded.product_id,environment=excluded.environment,spec=excluded.spec RETURNING id`,
		server, in.Spec.Project, in.ProductID, in.Environment, string(spec), now()).Scan(&id)
	return id, err
}

// handleDockerSave keeps how an app is deployed. Nothing on the server changes,
// so it works on watch-only ones too.
func (p *Panel) handleDockerSave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[dockerSettings](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	sv, a, err := p.dockerTarget(r.Context(), r.PathValue("sid"), r.PathValue("project"), false)
	if err != nil {
		return err
	}
	// Where the app is comes from the server, never from the browser.
	if a != nil {
		in.Spec.DockerRef = a.Spec.DockerRef
	} else {
		found, err := p.dockerSpec(r.Context(), sv, nil, r.PathValue("project"))
		if err != nil {
			return err
		}
		in.Spec.DockerRef = found.DockerRef
	}
	if err := p.checkDocker(r.Context(), &in); err != nil {
		return err
	}
	id, err := p.saveDocker(r.Context(), sv.ID, in)
	if err != nil {
		return err
	}
	p.log(r, s, "docker.settings", in.Spec.Project, "on "+sv.Name)
	return reply(w, map[string]any{"id": id})
}

func (p *Panel) handleDockerLogs(w http.ResponseWriter, r *http.Request, s *session) error {
	project := r.PathValue("project")
	if project == "-" { // a container that Compose didn't start
		project = ""
	}
	return p.streamLines(w, r, r.PathValue("sid"), wire.OpDockerLogs, wire.DockerAction{DockerRef: wire.DockerRef{Project: project}, Target: r.URL.Query().Get("target")})
}

// handleDockerAction starts and restarts. Stopping is a confirmed action.
func (p *Panel) handleDockerAction(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Target, Action string }](r)
	if err != nil {
		return err
	}
	if in.Action != "start" && in.Action != "restart" {
		return userErr(400, "Pick start or restart.")
	}
	project := r.PathValue("project")
	if project == "-" {
		project = ""
	}
	sv, _, err := p.dockerTarget(r.Context(), r.PathValue("sid"), project, true)
	if err != nil {
		return err
	}
	if err := p.within(r.Context(), 2*time.Minute, sv.ID, wire.OpDockerAction, wire.DockerAction{DockerRef: wire.DockerRef{Project: project}, Target: in.Target, Action: in.Action}, nil); err != nil {
		return err
	}
	p.log(r, s, "docker."+in.Action, strings.Trim(project+" "+in.Target, " "), "on "+sv.Name)
	return reply(w, nil)
}

func (p *Panel) handleDockerDeploy(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Version string
		Back    int64
	}](r)
	if err != nil {
		return err
	}
	sv, a, err := p.dockerTarget(r.Context(), r.PathValue("sid"), r.PathValue("project"), true)
	if err != nil {
		return err
	}
	if a == nil {
		return userErr(http.StatusConflict, "Look over the deploy settings and save them first.")
	}
	in.Version = strings.TrimSpace(in.Version)
	before := in.Back == wire.DockerBefore
	if before {
		in.Version = ""
	}
	if a.Spec.VersionVar != "" && !before && !wire.ValidImageTag(in.Version) {
		return userErr(400, "Enter the version, such as 1.4.2 or the tag your build gave its images.")
	}
	title := "Deploy " + a.Project + " " + in.Version
	switch {
	case before:
		title = "Put " + a.Project + " back to the version before"
	case in.Back != 0:
		title = "Put " + a.Project + " back to " + in.Version
	case a.Spec.VersionVar == "":
		title = "Update " + a.Project
	}
	job, err := p.start(Job{Kind: "deploy", Title: title, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpDockerDeploy, wire.DockerDeploy{Spec: a.Spec, Version: in.Version, Back: in.Back}, nil, progress(out))
	})
	if err != nil {
		return err
	}
	p.log(r, s, "docker.deploy", a.Project, title+" on "+sv.Name)
	return reply(w, job)
}

// --- .env and the compose file

func (p *Panel) dockerEnv(r *http.Request) (*wire.DockerEnv, string, error) {
	sv, a, err := p.dockerTarget(r.Context(), r.PathValue("sid"), r.PathValue("project"), false)
	if err != nil {
		return nil, "", err
	}
	var env wire.DockerEnv
	return &env, sv.Name, p.quick(r.Context(), sv.ID, wire.OpDockerEnv, refTo(a, r.PathValue("project")), &env)
}

// handleDockerEnv gives names only. The panel can't tell which values in a
// file it didn't write are secret, so it treats them all that way.
func (p *Panel) handleDockerEnv(w http.ResponseWriter, r *http.Request, s *session) error {
	env, _, err := p.dockerEnv(r)
	if err != nil {
		return err
	}
	keys := []string{}
	for _, v := range env.Vars {
		keys = append(keys, v.Key)
	}
	return reply(w, map[string]any{"keys": keys, "sum": env.Sum, "saves": env.Saves})
}

func (p *Panel) handleDockerEnvReveal(w http.ResponseWriter, r *http.Request, s *session) error {
	if s.elevated < now() {
		return userErr(http.StatusForbidden, "Enter a 2FA code to see secrets.")
	}
	env, on, err := p.dockerEnv(r)
	if err != nil {
		return err
	}
	out := map[string]string{}
	for _, v := range env.Vars {
		out[v.Key] = v.Value
	}
	p.log(r, s, "env.reveal", r.PathValue("project")+" on "+on, "values shown: "+strconv.Itoa(len(out)))
	return reply(w, out)
}

func (p *Panel) handleDockerEnvSave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.DockerEnvSave](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	var names []string
	for _, v := range in.Set {
		if !wire.ValidEnvKey(v.Key) {
			return userErr(400, v.Key+" isn't a valid variable name.")
		}
		names = append(names, "set "+v.Key)
	}
	for _, k := range in.Unset {
		names = append(names, "removed "+k)
	}
	if in.Undo != 0 {
		names = []string{"put back the file of " + when(in.Undo)}
	}
	if len(names) == 0 {
		return userErr(400, "Nothing was changed.")
	}
	return p.dockerChange(w, r, s, "env.save", "Change the env vars of ", strings.Join(names, ", "), wire.OpDockerEnvSave, func(spec wire.DockerSpec) any {
		in.Spec = spec
		return in
	})
}

// dockerChange runs a change to one app as a job.
func (p *Panel) dockerChange(w http.ResponseWriter, r *http.Request, s *session, action, title, detail, op string, req func(wire.DockerSpec) any) error {
	project := r.PathValue("project")
	sv, a, err := p.dockerTarget(r.Context(), r.PathValue("sid"), project, true)
	if err != nil {
		return err
	}
	spec, err := p.dockerSpec(r.Context(), sv, a, project)
	if err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "docker", Title: title + project, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, op, req(spec), nil, progress(out))
	})
	if err != nil {
		return err
	}
	p.log(r, s, action, project+" on "+sv.Name, detail)
	return reply(w, job)
}

func (p *Panel) handleDockerFile(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil { // people write passwords in these
		return err
	}
	sv, a, err := p.dockerTarget(r.Context(), r.PathValue("sid"), r.PathValue("project"), false)
	if err != nil {
		return err
	}
	var f wire.DockerFile
	if err := p.quick(r.Context(), sv.ID, wire.OpDockerFile, refTo(a, r.PathValue("project")), &f); err != nil {
		return err
	}
	return reply(w, f)
}

// A compose file can give a container the whole server, so writing one takes a
// 2FA code.
func (p *Panel) handleDockerFileSave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Text, IfSum, Code string }](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	return p.dockerChange(w, r, s, "docker.file", "Change the compose file of ", "", wire.OpDockerSave, func(spec wire.DockerSpec) any {
		return wire.DockerFileSave{Spec: spec, Text: in.Text, IfSum: in.IfSum}
	})
}

// --- new apps, and Docker itself

func (p *Panel) handleDockerAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Name, Compose, Env, Environment, Code string
		ProductID                             int64
	}](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	if !wire.ValidProject(in.Name) {
		return userErr(400, "The name can have lower-case letters, digits, dashes and underscores.")
	}
	sv, _, err := p.dockerTarget(r.Context(), r.PathValue("sid"), in.Name, true)
	if err != nil {
		return err
	}
	if err := p.checkDocker(r.Context(), &dockerSettings{ProductID: in.ProductID, Environment: in.Environment, Spec: wire.DockerSpec{
		DockerRef: wire.DockerRef{Project: in.Name, Dir: "/x", Files: []string{"/x/x"}}, HealthSecs: 90}}); err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	var info wire.DockerInfo
	if err := p.quick(r.Context(), sv.ID, wire.OpDockerCreate, wire.DockerCreate{Project: in.Name, Compose: in.Compose, Env: in.Env}, &info); err != nil {
		return err
	}
	if _, err := p.saveDocker(r.Context(), sv.ID, dockerSettings{ProductID: in.ProductID, Environment: in.Environment, Spec: info.Suggest}); err != nil {
		return err
	}
	p.log(r, s, "docker.add", in.Name, "on "+sv.Name)
	return reply(w, map[string]any{"spec": info.Suggest, "version": info.Version})
}

func (p *Panel) handleDockerInstall(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, _, err := p.dockerTarget(r.Context(), r.PathValue("sid"), "", true)
	if err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "stack", Title: "Install Docker on " + sv.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpDockerInstall, nil, nil, progress(out))
	})
	if err != nil {
		return err
	}
	p.log(r, s, "docker.install", sv.Name, "")
	return reply(w, job)
}

func (p *Panel) handleDockerLogin(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.DockerLogin](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	in.Registry, in.User, in.Password = strings.ToLower(strings.TrimSpace(in.Registry)), strings.TrimSpace(in.User), strings.TrimSpace(in.Password)
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	sv, _, err := p.dockerTarget(r.Context(), r.PathValue("sid"), "", true)
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), sv.ID, wire.OpDockerLogin, in, nil); err != nil {
		return err
	}
	p.log(r, s, "docker.login", in.Registry, "as "+in.User+" on "+sv.Name)
	return reply(w, nil)
}

// --- confirmed actions. The target is "<server>:<project>", and for stopping
// "<server>:<project>:<container>" with either of the last two empty.

func previewDockerStop(p *Panel, ctx context.Context, target string) (*Preview, error) {
	server, rest, _ := strings.Cut(target, ":")
	project, one, _ := strings.Cut(rest, ":")
	sv, a, err := p.dockerTarget(ctx, server, project, true)
	if err != nil {
		return nil, err
	}
	var l wire.DockerList
	if err := p.quick(ctx, sv.ID, wire.OpDockerList, nil, &l); err != nil {
		return nil, err
	}
	pool := l.Others
	if project != "" {
		i := slices.IndexFunc(l.Apps, func(x wire.DockerApp) bool { return x.Project == project })
		if i < 0 {
			return nil, errNotFound
		}
		pool = l.Apps[i].Containers
	}
	name := one
	if one == "" {
		name = project
	}
	pv := &Preview{Title: "Stop " + name + " on " + sv.Name, Type: name, Verb: "Stop", Goes: []string{}, TwoFA: a != nil && a.Environment == "production",
		Notes: []string{"Nothing is deleted. It stays off until someone starts it again, also after the server restarts, or until the next deploy."}}
	for _, c := range pool {
		if (one == "" || c.Name == one || c.Service == one) && c.State == "running" {
			pv.Goes = append(pv.Goes, c.Name+" stops answering")
		}
	}
	if len(pv.Goes) == 0 {
		pv.Block = name + " isn't running."
	}
	return pv, nil
}

func runDockerStop(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	server, rest, _ := strings.Cut(target, ":")
	project, one, _ := strings.Cut(rest, ":")
	return nil, p.within(ctx, 2*time.Minute, server, wire.OpDockerAction, wire.DockerAction{DockerRef: wire.DockerRef{Project: project}, Target: one, Action: "stop"}, nil)
}

const dockerMade = "/srv/iwos/docker/" // where the agent puts apps made here

func previewDockerRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	server, project, _ := strings.Cut(target, ":")
	sv, a, err := p.dockerTarget(ctx, server, project, false)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, errNotFound
	}
	last, err := p.points(ctx, "s.kind='docker' AND s.app_id=?", a.ID)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(a.Spec.Dir, dockerMade) || sv.Destroyed != 0 {
		return &Preview{Title: "Forget the settings of " + project, Type: project, Verb: "Forget settings", Goes: []string{"How the panel deploys " + project + ", and its backup schedules"},
			Notes: []string{"The app was there before the panel, so nothing of it on " + sv.Name + " is stopped or deleted.", fmt.Sprintf("Its %d backups stay.", len(last))}}, nil
	}
	pv := &Preview{Title: "Delete " + project, Type: project, Verb: "Delete Docker app", TwoFA: a.Environment == "production",
		Goes: []string{"The Docker app " + project + " on " + sv.Name + " with all its containers", "Its folder " + a.Spec.Dir + ", with .env", "Its deploy settings and backup schedules"},
		Notes: []string{fmt.Sprintf("The folder waits in /srv/iwos/trash/.docker on the server for %d days.", wire.TrashDays),
			"Its volumes, which hold the data, are never deleted by the panel. To free the space, remove them on the server with docker volume rm."}}
	if err := p.manageable(sv); err != nil {
		pv.Block = err.Error()
	} else if !sv.Online {
		pv.Block = sv.Name + " is offline, so the app can't be stopped there."
	}
	if len(last) == 0 {
		pv.Notes = append(pv.Notes, "It has no backup.")
	} else {
		pv.Notes = append(pv.Notes, "Its latest backup is from "+when(last[0].At)+". Backups stay until you delete them.")
	}
	return pv, nil
}

func runDockerRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	server, project, _ := strings.Cut(target, ":")
	sv, a, err := p.dockerTarget(ctx, server, project, false)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, errNotFound
	}
	forget := func() error {
		tx, err := p.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, q := range []string{"DELETE FROM plans WHERE kind='docker' AND app_id=?", "DELETE FROM docker_apps WHERE id=?"} {
			if _, err := tx.Exec(q, a.ID); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	if !strings.HasPrefix(a.Spec.Dir, dockerMade) || sv.Destroyed != 0 {
		return nil, forget()
	}
	return p.start(Job{Kind: "delete", Title: "Delete " + project, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		if err := p.call(ctx, sv.ID, wire.OpDockerRemove, a.Spec, nil, progress(out)); err != nil {
			return err
		}
		return forget()
	})
}

// --- backups

func dockerFolder(a *DockerApp) string { return fmt.Sprintf("docker-%s-%d", a.Project, a.created) }

func (p *Panel) backupDocker(ctx context.Context, id int64, st *Store, keep wire.Keep, out func(wire.Progress)) (a *DockerApp, res wire.DockerBackupResult, err error) {
	if a, err = p.dockerApp(ctx, id); err != nil {
		return
	}
	done, err := p.turn(ctx, a.ServerID)
	if err != nil {
		return
	}
	defer done()
	err = p.call(ctx, a.ServerID, wire.OpDockerBackup, wire.DockerBackup{Repo: st.repo(dockerFolder(a)), Spec: a.Spec, Keep: keep}, &res, progress(out))
	return
}

// dockerRestoreTarget reads "backup:what", where what is all, files or data.
func (p *Panel) dockerRestoreTarget(ctx context.Context, target string) (pt *Point, st *Store, a *DockerApp, what string, err error) {
	id, what, _ := strings.Cut(target, ":")
	if pt, st, err = p.point(ctx, targetID(id)); err != nil {
		return
	}
	if pt.Kind != "docker" || pt.Detail.Docker == nil || what != "all" && what != "files" && what != "data" {
		err = errNotFound
		return
	}
	a, err = p.dockerApp(ctx, pt.AppID)
	return
}

func previewDockerRestore(p *Panel, ctx context.Context, target string) (*Preview, error) {
	pt, _, a, what, err := p.dockerRestoreTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	d := pt.Detail.Docker
	pv := &Preview{Title: "Restore " + a.Project + " on " + a.Server, Type: a.Project, Verb: "Restore over the live app", TwoFA: true, Goes: []string{}}
	if what != "data" {
		pv.Goes = append(pv.Goes, "The compose file, .env and other files in "+a.Spec.Dir+" as they are now, replaced by those of "+when(pt.At))
		if d.Version != "" {
			pv.Goes = append(pv.Goes, "The version that runs now, replaced by "+d.Version)
		}
	}
	if what != "files" {
		for _, b := range d.DBs {
			pv.Goes = append(pv.Goes, "Everything in "+b.Service+" since then: "+strings.Join(b.Names, ", "))
		}
		for _, v := range d.Volumes {
			pv.Goes = append(pv.Goes, "The content of the volume "+v.Name+" as it is now")
		}
	}
	pv.Notes = []string{"A fresh backup is made first; if that fails, nothing changes.", "The app is off while its data is put back.", "Files in the folder that aren't in the backup stay."}
	return pv, nil
}

func runDockerRestore(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	pt, st, a, what, err := p.dockerRestoreTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "restore-backup", Title: "Restore " + a.Project + " to " + when(pt.At), ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if err := p.backup(ctx, "docker", a.ID, "", pt.StoreID, wire.Keep{}, "before a restore", out); err != nil {
				return err
			}
			// Today's way of deploying it, with the variables of then.
			d := *pt.Detail.Docker
			vars := d.Spec.Vars
			d.Spec = a.Spec
			d.Spec.Vars = vars
			return p.call(ctx, a.ServerID, wire.OpDockerRestore, wire.DockerRestore{Repo: st.repo(pt.folder), Snapshot: pt.Snapshot, Detail: d, Files: what != "data", Data: what != "files"}, nil, progress(out))
		})
}

// handleDockerRecover brings a Docker app up on a server that doesn't have it.
func (p *Panel) handleDockerRecover(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ ServerID, Environment string }](r)
	if err != nil {
		return err
	}
	if err := admins(s); err != nil {
		return err
	}
	pt, st, err := p.point(r.Context(), id)
	if err != nil {
		return err
	}
	if pt.Kind != "docker" || pt.Detail.Docker == nil {
		return errNotFound
	}
	d := *pt.Detail.Docker
	sv, there, err := p.dockerTarget(r.Context(), in.ServerID, d.Spec.Project, true)
	if err != nil {
		return err
	}
	if there != nil {
		return userErr(http.StatusConflict, sv.Name+" already has a Docker app named "+d.Spec.Project+". To go back there, restore over the live app.")
	}
	set := dockerSettings{Environment: in.Environment, Spec: d.Spec}
	was, _ := p.dockerApp(r.Context(), pt.AppID)
	if was != nil {
		set.ProductID = was.ProductID
	}
	if err := p.checkDocker(r.Context(), &set); err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "restore-backup", Title: "Bring " + d.Spec.Project + " up on " + sv.Name, ServerID: sv.ID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if err := p.call(ctx, sv.ID, wire.OpDockerInstall, nil, nil, progress(out)); err != nil {
				return err
			}
			if err := p.call(ctx, sv.ID, wire.OpDockerRestore, wire.DockerRestore{Repo: st.repo(pt.folder), Snapshot: pt.Snapshot, Detail: d, Files: true, Data: true, New: true}, nil, progress(out)); err != nil {
				return err
			}
			if was != nil {
				if old, err := p.server(ctx, was.ServerID); err == nil && old.Destroyed != 0 { // it moved, with its backups
					_, err := p.db.Exec("UPDATE docker_apps SET server_id=? WHERE id=?", sv.ID, was.ID)
					return err
				}
			}
			_, err := p.saveDocker(ctx, sv.ID, set)
			return err
		})
	if err != nil {
		return err
	}
	p.log(r, s, "docker.recover", d.Spec.Project, "on "+sv.Name)
	return reply(w, job)
}
