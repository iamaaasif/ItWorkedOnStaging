package panel

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Every destructive action goes through this file, and only through it:
//
//  1. POST /api/confirm says exactly what would go and hands out a one-time
//     token.
//  2. POST /api/confirm/run needs that token, the typed name, and for risky
//     actions a fresh 2FA code. It looks again first, and refuses if anything
//     in the preview has changed.
//
// There is no force flag. To add a destructive action, add it to destroyers.

const confirmLife = 10 * time.Minute

type Preview struct {
	Title string   `json:"title"`
	Goes  []string `json:"goes"`  // what will be gone
	Notes []string `json:"notes"` // what depends on it, and how to get it back
	Type  string   `json:"type"`  // what the person has to type
	TwoFA bool     `json:"twoFA"`
	Verb  string   `json:"verb"`  // text of the last button
	Block string   `json:"block"` // set when it can't be done at all
}

type destroyer struct {
	preview func(p *Panel, ctx context.Context, target string) (*Preview, error)
	run     func(p *Panel, ctx context.Context, s *session, target string) (*Job, error)
}

var destroyers map[string]destroyer

func init() {
	destroyers = map[string]destroyer{
		"app.delete":       {previewAppDelete, runAppDelete},
		"backup.delete":    {previewBackupDelete, runBackupDelete},
		"backup.restore":   {previewBackupRestore, runBackupRestore},
		"cyberpanel.box":   {previewCyberBoxDelete, runCyberBoxDelete},
		"cyberpanel.site":  {previewCyberSiteDelete, runCyberSiteDelete},
		"database.remove":  {previewDatabaseRemove, runDatabaseRemove},
		"database.sql":     {previewSQL, runSQL},
		"docker.images":    {previewDockerClean, runDockerClean},
		"docker.remove":    {previewDockerRemove, runDockerRemove},
		"docker.restore":   {previewDockerRestore, runDockerRestore},
		"docker.stop":      {previewDockerStop, runDockerStop},
		"db.restore":       {previewOwnRestore, runOwnRestore},
		"db.sql":           {previewOwnSQL, runOwnSQL},
		"db.mongo":         {previewOwnMongo, runOwnMongo},
		"check.remove":     {previewCheckRemove, runCheckRemove},
		"domain.remove":    {previewDomainRemove, runDomainRemove},
		"domain.takeover":  {previewTakeover, runTakeover},
		"droplet.destroy":  {previewDropletDestroy, runDropletDestroy},
		"droplet.restore":  {previewSnapshotRestore, runSnapshotRestore},
		"run.stop":         {previewRunStop, runRunStop},
		"run.logs":         {previewRunLogs, runRunLogs},
		"mail.restore":     {previewBoxRestore, runBoxRestore},
		"mail.alias":       {previewAliasDelete, runAliasDelete},
		"mail.box":         {previewBoxDelete, runBoxDelete},
		"mail.domain":      {previewMailDomainDelete, runMailDomainDelete},
		"mail.queue":       {previewQueueDelete, runQueueDelete},
		"mail.takeover":    {previewMailTakeover, runMailTakeover},
		"plan.delete":      {previewPlanDelete, runPlanDelete},
		"server.manage":    {previewManage, runManage},
		"server.reboot":    {previewReboot, runReboot},
		"store.remove":     {previewStoreRemove, runStoreRemove},
		"app.unprotect":    {previewAppUnprotect, runAppUnprotect},
		"env.restore":      {previewEnvRestore, runEnvRestore},
		"file.delete":      {previewFileDelete, runFileDelete},
		"product.delete":   {previewProductDelete, runProductDelete},
		"team.remove":      {previewTeamRemove, runTeamRemove},
		"server.remove":    {previewServerRemove, runServerRemove},
		"server.unprotect": {previewServerUnprotect, runServerUnprotect},
	}
}

func (p *Panel) handlePreview(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Kind, Target string }](r)
	if err != nil {
		return err
	}
	d, ok := destroyers[in.Kind]
	if !ok {
		return errNotFound
	}
	if !s.canDestroy() {
		return userErr(http.StatusForbidden, "Only owners and admins can do this.")
	}
	if s.Limited && !limitedKind[in.Kind] {
		return userErr(http.StatusForbidden, closedToLimited)
	}
	if err := ownersOnly(s, in.Kind); err != nil {
		return err
	}
	pv, err := d.preview(p, r.Context(), in.Target)
	if err != nil {
		return err
	}
	if pv.Block != "" {
		return reply(w, map[string]any{"preview": pv, "token": ""})
	}
	tok := base64.RawURLEncoding.EncodeToString(random(24))
	h := sha256.Sum256([]byte(tok))
	b, _ := json.Marshal(pv)
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO confirms(hash,session,kind,target,preview,expires_at) VALUES(?,?,?,?,?,?)",
		h[:], s.hash, in.Kind, in.Target, string(b), time.Now().Add(confirmLife).Unix()); err != nil {
		return err
	}
	return reply(w, map[string]any{"preview": pv, "token": tok})
}

func (p *Panel) handleConfirm(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Token, Typed, Code string }](r)
	if err != nil {
		return err
	}
	if !s.canDestroy() {
		return userErr(http.StatusForbidden, "Only owners and admins can do this.")
	}
	h := sha256.Sum256([]byte(in.Token))
	var kind, target, shown string
	err = p.db.QueryRowContext(r.Context(), "SELECT kind,target,preview FROM confirms WHERE hash=? AND session=? AND expires_at>?", h[:], s.hash, now()).Scan(&kind, &target, &shown)
	if errors.Is(err, sql.ErrNoRows) {
		return userErr(http.StatusConflict, "This confirmation has expired. Start again.")
	}
	if err != nil {
		return err
	}
	if err := ownersOnly(s, kind); err != nil {
		return err
	}
	var pv Preview
	if err := json.Unmarshal([]byte(shown), &pv); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(in.Typed), []byte(pv.Type)) != 1 {
		return userErr(400, "The name doesn't match.")
	}
	if pv.TwoFA {
		if err := p.check2FA(r, s, in.Code); err != nil {
			return err
		}
	}
	// Spend the token before doing anything. Two clicks can't run it twice.
	res, err := p.db.ExecContext(r.Context(), "DELETE FROM confirms WHERE hash=?", h[:])
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return userErr(http.StatusConflict, "This was already confirmed.")
	}
	d := destroyers[kind]
	fresh, err := d.preview(p, r.Context(), target)
	if err != nil {
		return err
	}
	if b, _ := json.Marshal(fresh); string(b) != shown {
		return userErr(http.StatusConflict, "Something changed since the preview was made. Look at it again.")
	}
	p.log(r, s, kind, pv.Type, "confirmed: "+strings.Join(pv.Goes, "; "))
	job, err := d.run(p, context.WithoutCancel(r.Context()), s, target)
	if err != nil {
		p.log(r, s, kind+".failed", pv.Type, err.Error())
		return err
	}
	return reply(w, map[string]any{"job": job})
}

// ownersOnly keeps admins from changing the team.
func ownersOnly(s *session, kind string) error {
	if strings.HasPrefix(kind, "team.") {
		return s.atLeast("owner")
	}
	return nil
}

func (p *Panel) targetApp(ctx context.Context, target string) (*App, error) {
	id, err := strconv.ParseInt(target, 10, 64)
	if err != nil {
		return nil, errNotFound
	}
	a, err := p.app(ctx, id)
	if err == nil && a.Deleted != 0 {
		err = userErr(http.StatusConflict, a.Name+" is already in the trash.")
	}
	return a, err
}

// --- apps

func previewAppDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	a, err := p.targetApp(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Delete " + a.Name, Type: a.Name, Verb: "Move to trash", TwoFA: a.Environment == "production"}
	if a.Protected {
		pv.Block = a.Name + " is protected. Remove the protection first."
		return pv, nil
	}
	sv, err := p.server(noLimit(ctx), a.ServerID)
	if err != nil {
		return nil, err
	}
	if !sv.Online && sv.Destroyed == 0 {
		pv.Block = a.Server + " is offline, so the app can't be stopped there."
		return pv, nil
	}
	pv.Goes = []string{fmt.Sprintf("The app %s (%s, %s) on %s", a.Name, a.Product, a.Environment, a.Server)}
	if a.Live != "" {
		pv.Goes = append(pv.Goes, "The running process, release "+a.Live, "All its releases, and its files in shared/")
	}
	_, own, err := p.readVars(ctx, p.db, scope{Product: a.ProductID, App: a.ID, Env: a.Environment})
	if err != nil {
		return nil, err
	}
	if len(own) > 0 {
		pv.Goes = append(pv.Goes, fmt.Sprintf("Its %d env vars", len(own)))
	}
	pv.Notes = []string{fmt.Sprintf("It stops straight away. Everything stays in the trash for %d days and can be restored in one click.", wire.TrashDays),
		"Nothing in Git, DigitalOcean or Cloudflare is touched."}
	ds, err := p.domains(ctx, "d.app_id=?", a.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		pv.Goes = append(pv.Goes, d.Host+" stops answering")
	}
	if len(ds) > 0 {
		pv.Notes[1] = fmt.Sprintf("Nothing in Git or DigitalOcean is touched. The DNS records go after the %d days.", wire.TrashDays)
	}
	dbs, err := p.databases(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range dbs {
		if d.Cluster == "" {
			pv.Goes = append(pv.Goes, "Its database "+d.Name)
		} else {
			pv.Notes = append(pv.Notes, "The database "+d.Name+" stays in "+d.ClusterName+".")
		}
	}
	last, err := p.lastBackup(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	if last == nil {
		pv.Notes = append(pv.Notes, "It has no backup, so after that it is gone for good.")
	} else {
		pv.Notes = append(pv.Notes, "Its latest backup is from "+when(last.At)+". Backups stay until you delete them.")
	}
	return pv, nil
}

func runAppDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	a, err := p.targetApp(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.busy(ctx, a.ID); err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "delete", Title: "Move " + a.Name + " to the trash", AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			out(wire.Progress{Step: "Move to trash"})
			if sv, err := p.server(noLimit(ctx), a.ServerID); err != nil {
				return err
			} else if sv.Destroyed != 0 { // nothing is left there to move
				_, err := p.db.Exec("UPDATE apps SET deleted_at=? WHERE id=?", now(), a.ID)
				return err
			}
			if err := p.call(ctx, a.ServerID, wire.OpAppTrash, wire.AppRef{App: a.Name}, nil, nil); err != nil {
				return err
			}
			out(wire.Progress{Step: "Move to trash", Done: true})
			_, err := p.db.Exec("UPDATE apps SET deleted_at=? WHERE id=?", now(), a.ID)
			return err
		})
}

func previewAppUnprotect(p *Panel, ctx context.Context, target string) (*Preview, error) {
	a, err := p.targetApp(ctx, target)
	if err != nil {
		return nil, err
	}
	return &Preview{Title: "Remove protection from " + a.Name, Type: a.Name, Verb: "Remove protection", TwoFA: true,
		Goes: []string{"The protected flag on " + a.Name}, Notes: []string{"Nothing is deleted now. Without the flag the app can be deleted, with its own confirmation."}}, nil
}

func runAppUnprotect(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	_, err := p.db.ExecContext(ctx, "UPDATE apps SET protected=0 WHERE id=?", target)
	return nil, err
}

// --- files. The target is "<app id>:<path>".

func (p *Panel) targetFile(ctx context.Context, target string) (*App, string, error) {
	id, file, _ := strings.Cut(target, ":")
	a, err := p.targetApp(ctx, id)
	return a, wire.CleanRel(file), err
}

func previewFileDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	a, file, err := p.targetFile(ctx, target)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(file, "shared/") {
		return nil, userErr(400, "Only files inside shared/ can be deleted.")
	}
	var dir wire.FileList
	if err := p.quick(ctx, a.ServerID, wire.OpFileList, wire.FileRef{App: a.Name, Path: path.Dir(file)}, &dir); err != nil {
		return nil, err
	}
	for _, e := range dir.Entries {
		if e.Name != path.Base(file) {
			continue
		}
		what := fmt.Sprintf("%s (%s)", file, size(e.Size))
		if e.Dir && e.Link == "" {
			what = "The folder " + file + " and everything in it"
		}
		return &Preview{Title: "Delete " + e.Name, Type: e.Name, Verb: "Move to trash", Goes: []string{what},
			Notes: []string{"Last changed " + e.Modified.Format("2 Jan 2006 15:04") + " UTC.", fmt.Sprintf("It stays in the trash for %d days and can be restored.", wire.TrashDays)}}, nil
	}
	return nil, errNotFound
}

func runFileDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	a, file, err := p.targetFile(ctx, target)
	if err != nil {
		return nil, err
	}
	return nil, p.quick(ctx, a.ServerID, wire.OpFileTrash, wire.FileRef{App: a.Name, Path: file}, nil)
}

func size(n int64) string {
	f, u := float64(n), 0
	units := []string{"B", "KB", "MB", "GB", "TB"}
	for f >= 1024 && u < len(units)-1 {
		f, u = f/1024, u+1
	}
	if u == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[u])
}

// --- products

func previewProductDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	id, _ := strconv.ParseInt(target, 10, 64)
	v, err := p.product(ctx, id)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Delete " + v.Name, Type: v.Name, Verb: "Delete product", TwoFA: true}
	var apps, vars int
	if err := p.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM apps WHERE product_id=?)+(SELECT count(*) FROM docker_apps WHERE product_id=?), (SELECT count(*) FROM env_vars WHERE product_id=? AND app_id=0)", id, id, id).Scan(&apps, &vars); err != nil {
		return nil, err
	}
	if apps > 0 {
		pv.Block = fmt.Sprintf("%s still has %d apps, counting ones in the trash. Delete those first, or move Docker apps to another product; trashed apps are purged after %d days.", v.Name, apps, wire.TrashDays)
		return pv, nil
	}
	pv.Goes = []string{"The product " + v.Name, fmt.Sprintf("%d shared env vars and their history", vars)}
	pv.Notes = []string{"This can't be undone."}
	return pv, nil
}

func runProductDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	_, err := p.db.ExecContext(ctx, "DELETE FROM products WHERE id=?", target)
	return nil, err
}

// --- servers. This detaches a server from the panel; it doesn't destroy it.

func previewServerRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, err := p.server(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Detach " + sv.Name, Type: sv.Name, Verb: "Detach server", TwoFA: true}
	switch {
	case sv.Protected:
		pv.Block = sv.Name + " is protected. Remove the protection first."
		return pv, nil
	case sv.Apps > 0:
		pv.Block = fmt.Sprintf("%d apps still run on %s. Delete them first.", sv.Apps, sv.Name)
		return pv, nil
	}
	trashed, err := p.apps(ctx, "a.server_id=? AND a.deleted_at>0", sv.ID)
	if err != nil {
		return nil, err
	}
	var domains int
	if err := p.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM domains WHERE server_id=?)+(SELECT count(*) FROM mail_servers WHERE server_id=?)", sv.ID, sv.ID).Scan(&domains); err != nil {
		return nil, err
	}
	if domains > 0 && sv.Destroyed == 0 {
		pv.Block = sv.Name + " still has domains or mail set up here. Remove those first, so their settings aren't lost by surprise."
		return pv, nil
	}
	pv.Goes = []string{"The panel's link to " + sv.Name + "; its agent is refused from then on"}
	for _, a := range trashed {
		pv.Goes = append(pv.Goes, "The trashed app "+a.Name+" can no longer be restored from the panel")
	}
	pv.Notes = []string{"The droplet itself keeps running and nothing on it is deleted.", "It can be attached again with a new install command."}
	return pv, nil
}

func runServerRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	if err := p.forgetApps(ctx, "server_id=?", target); err != nil {
		return nil, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM domains WHERE server_id=?",
		"DELETE FROM mailboxes WHERE server_id=?",
		"DELETE FROM mail_aliases WHERE server_id=?",
		"DELETE FROM mail_domains WHERE server_id=?",
		"DELETE FROM mail_servers WHERE server_id=?",
		"DELETE FROM plans WHERE server_id=?",
		"DELETE FROM plans WHERE kind='docker' AND app_id IN (SELECT id FROM docker_apps WHERE server_id=?)",
		"DELETE FROM plans WHERE kind='db' AND app_id IN (SELECT id FROM own_dbs WHERE server_id=?)",
		"DELETE FROM docker_apps WHERE server_id=?",
		"DELETE FROM tags WHERE kind='server' AND ref=?",
		"DELETE FROM servers WHERE id=?",
	} {
		if _, err := tx.Exec(q, target); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if l, ok := p.hub.get(target); ok {
		l.peer.Close()
	}
	p.hub.history.Delete(target)
	return nil, nil
}

func previewServerUnprotect(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, err := p.server(ctx, target)
	if err != nil {
		return nil, err
	}
	return &Preview{Title: "Remove protection from " + sv.Name, Type: sv.Name, Verb: "Remove protection", TwoFA: true,
		Goes: []string{"The protected flag on " + sv.Name}, Notes: []string{"Nothing is deleted now. Without the flag the server can be detached, with its own confirmation."}}, nil
}

func runServerUnprotect(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	_, err := p.db.ExecContext(ctx, "UPDATE servers SET protected=0 WHERE id=?", target)
	return nil, err
}
