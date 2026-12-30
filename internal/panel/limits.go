package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// A person can be limited to some servers and products. A server brings
// everything on it. A product brings its apps, wherever they run, its shared
// env vars and what is linked to it, but not the servers they run on.
//
// The limit travels in the context of the request, and the functions that
// read servers, products, apps, Docker apps, domains, backups and so on leave
// out what is outside it. So an id in a request that isn't theirs looks like
// one that doesn't exist. Jobs run without a limit: it was checked before
// they started. In front of all that, limitedRoute closes every route that
// hasn't been looked at for this.

type limitKey struct{}

func withLimit(ctx context.Context, user int64) context.Context {
	return context.WithValue(ctx, limitKey{}, user)
}

// noLimit is for what the panel looks up for itself, such as the server of an
// app that the person may see.
func noLimit(ctx context.Context) context.Context {
	return context.WithValue(ctx, limitKey{}, int64(0))
}

func limitOf(ctx context.Context) int64 {
	id, _ := ctx.Value(limitKey{}).(int64)
	return id
}

// These give conditions for a WHERE. They only hold a number of ours, never
// text from a request.

func inServers(ctx context.Context, col string) string {
	if id := limitOf(ctx); id != 0 {
		return fmt.Sprintf("%s IN (SELECT server_id FROM limits WHERE user_id=%d AND server_id IS NOT NULL)", col, id)
	}
	return "1=1"
}

func inProducts(ctx context.Context, col string) string {
	if id := limitOf(ctx); id != 0 {
		return fmt.Sprintf("%s IN (SELECT product_id FROM limits WHERE user_id=%d AND product_id IS NOT NULL)", col, id)
	}
	return "1=1"
}

// inReach is for a row with a server and a product: either is enough.
func inReach(ctx context.Context, server, product string) string {
	return "(" + inServers(ctx, server) + " OR " + inProducts(ctx, product) + ")"
}

func inApps(ctx context.Context, col string) string {
	if limitOf(ctx) == 0 {
		return "1=1"
	}
	return col + " IN (SELECT id FROM apps WHERE " + inReach(ctx, "server_id", "product_id") + ")"
}

func inDocker(ctx context.Context, col string) string {
	if limitOf(ctx) == 0 {
		return "1=1"
	}
	return col + " IN (SELECT id FROM docker_apps WHERE " + inReach(ctx, "server_id", "product_id") + ")"
}

// inOwn is for the databases that the panel didn't make. One in a container
// belongs to the Docker app that it is part of.
func inOwn(ctx context.Context, col string) string {
	if limitOf(ctx) == 0 {
		return "1=1"
	}
	return col + ` IN (SELECT id FROM own_dbs WHERE ` + inServers(ctx, "server_id") + ` OR EXISTS (SELECT 1 FROM docker_apps k
		WHERE k.server_id=own_dbs.server_id AND substr(own_dbs.place,1,length(k.project)+8)='docker/'||k.project||'/' AND ` + inProducts(ctx, "k.product_id") + `))`
}

// inBackups is for a plan or a backup, under the name that the query gave it.
func inBackups(ctx context.Context, t string) string {
	if limitOf(ctx) == 0 {
		return "1=1"
	}
	return "CASE " + t + ".kind WHEN 'app' THEN " + inApps(ctx, t+".app_id") + " WHEN 'docker' THEN " + inDocker(ctx, t+".app_id") +
		" WHEN 'db' THEN " + inOwn(ctx, t+".app_id") + " WHEN 'mail' THEN " + inServers(ctx, t+".server_id") +
		" WHEN 'server' THEN " + inServers(ctx, t+".server_id") + " ELSE 0 END"
}

// inJobs also gives people the jobs that they started themselves. Names are
// unique in the team.
func inJobs(ctx context.Context) string {
	id := limitOf(ctx)
	if id == 0 {
		return "1=1"
	}
	return fmt.Sprintf("(%s OR app_id<>0 AND %s OR by=(SELECT name FROM users WHERE id=%d))", inServers(ctx, "server_id"), inApps(ctx, "app_id"), id)
}

func (p *Panel) reaches(ctx context.Context, cond, value string, args ...any) bool {
	if limitOf(ctx) == 0 {
		return true
	}
	var n int
	err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT "+value+" AS v) WHERE "+cond, args...).Scan(&n)
	return err == nil && n > 0
}

func (p *Panel) reachesServer(ctx context.Context, id string) bool {
	return p.reaches(ctx, inServers(ctx, "v"), "?", id)
}

func (p *Panel) reachesProduct(ctx context.Context, id int64) bool {
	return p.reaches(ctx, inProducts(ctx, "v"), "?", id)
}

// reachesLinked is for something at DigitalOcean that is linked to a product.
func (p *Panel) reachesLinked(ctx context.Context, kind, ref string) bool {
	return p.reaches(ctx, "EXISTS (SELECT 1 FROM product_links WHERE kind=? AND ref=v AND "+inProducts(ctx, "product_id")+")", "?", ref, kind)
}

// --- routes

const closedToLimited = "You work with some servers and products only. This is about all of them, so ask the owner."

// limitedRoute lists what limited people can use besides the routes of a
// server, which are open when the server is theirs. A route that isn't here
// is closed to them.
var limitedRoute = map[string]bool{
	"POST /api/logout": true, "POST /api/elevate": true, "GET /api/live": true, "GET /api/overview": true, "GET /api/audit": true,
	"GET /api/servers": true, "GET /api/docker": true, "GET /api/links": true, "PUT /api/tags": true,

	"GET /api/mail": true, "POST /api/mail/domains": true, "POST /api/mail/boxes": true, "PUT /api/mail/boxes": true,
	"PUT /api/mail/aliases": true, "GET /api/mail/check": true, "POST /api/mail/dns": true,

	"GET /api/domains": true, "POST /api/domains": true, "PUT /api/domains/{id}": true, "POST /api/domains/{id}/retry": true,
	"GET /api/cloudflare": true,

	"GET /api/checks": true, "POST /api/checks": true, "GET /api/checks/{id}": true, "PUT /api/checks/{id}": true,

	"GET /api/backups": true, "POST /api/backups/run": true, "PUT /api/backups/plan": true, "POST /api/backups/{id}/copy": true,
	"POST /api/backups/{id}/recover": true, "POST /api/backups/{id}/docker": true, "GET /api/backups/{id}/download": true,

	"GET /api/databases": true, "GET /api/databases/{id}/tables": true, "GET /api/databases/{id}/rows": true, "GET /api/databases/{id}/slow": true, "POST /api/databases/{id}/query": true,

	"GET /api/products": true, "GET /api/products/{id}": true, "PUT /api/products/{id}": true,

	"GET /api/env": true, "PUT /api/env": true, "GET /api/env/reveal": true, "GET /api/env/history": true, "POST /api/env/rollback": true,
	"POST /api/env/export": true, "POST /api/env/open": true,

	"GET /api/apps": true, "POST /api/apps": true, "GET /api/apps/{id}": true, "PUT /api/apps/{id}": true,
	"POST /api/apps/{id}/provision": true, "POST /api/apps/{id}/deploy": true, "POST /api/apps/{id}/rollback": true,
	"POST /api/apps/{id}/restart": true, "POST /api/apps/{id}/protect": true, "POST /api/apps/{id}/restore": true,
	"GET /api/apps/{id}/logs": true, "POST /api/apps/{id}/url": true, "GET /api/apps/{id}/files": true, "GET /api/apps/{id}/zip": true,
	"POST /api/apps/{id}/unzip": true, "GET /api/apps/{id}/image": true, "GET /api/apps/{id}/file": true, "PUT /api/apps/{id}/file": true,
	"GET /api/apps/{id}/download": true, "POST /api/apps/{id}/upload": true, "POST /api/apps/{id}/folder": true, "POST /api/apps/{id}/rename": true,
	"GET /api/apps/{id}/search": true, "GET /api/apps/{id}/trash": true, "POST /api/apps/{id}/trash/restore": true,

	"GET /api/jobs": true, "GET /api/jobs/{id}/stream": true, "POST /api/jobs/{id}/cancel": true,
	"POST /api/confirm": true, "POST /api/confirm/run": true,

	"GET /api/do": true, "GET /api/do/apps/{doid}": true, "POST /api/do/apps/{doid}/{act}": true, "GET /api/do/apps/{doid}/logs": true,
	"GET /api/do/apps/{doid}/follow": true, "GET /api/do/apps/{doid}/console": true,
}

// productDocker is what a product opens of a Docker app without its server.
// The compose file, the deploy settings and the .env that it reads can reach
// the whole server, so those aren't here.
var productDocker = map[string]bool{
	"GET /api/servers/{sid}/docker/{project}":                true,
	"POST /api/servers/{sid}/docker/{project}/action":        true,
	"POST /api/servers/{sid}/docker/{project}/deploy":        true,
	"GET /api/servers/{sid}/docker/{project}/logs":           true,
	"GET /api/servers/{sid}/docker/{project}/env":            true,
	"GET /api/servers/{sid}/docker/{project}/env/reveal":     true,
	"GET /api/servers/{sid}/docker/{project}/db":             true,
	"GET /api/servers/{sid}/docker/{project}/db/tables":      true,
	"GET /api/servers/{sid}/docker/{project}/db/rows":        true,
	"GET /api/servers/{sid}/docker/{project}/db/slow":        true,
	"POST /api/servers/{sid}/docker/{project}/db/query":      true,
	"PUT /api/servers/{sid}/docker/{project}/db/login":       true,
	"DELETE /api/servers/{sid}/docker/{project}/db/login":    true,
	"POST /api/servers/{sid}/docker/{project}/db/own":        true,
	"POST /api/servers/{sid}/docker/{project}/db/restore":    true,
	"GET /api/servers/{sid}/docker/{project}/files":          true,
	"GET /api/servers/{sid}/docker/{project}/files/read":     true,
	"GET /api/servers/{sid}/docker/{project}/files/size":     true,
	"GET /api/servers/{sid}/docker/{project}/files/download": true,
	"GET /api/servers/{sid}/docker/{project}/files/zip":      true,
}

// limitedKind lists the destructive actions that make sense for limited
// people. Each looks its target up in the usual way, so it has to be theirs.
var limitedKind = map[string]bool{
	"app.delete": true, "app.unprotect": true, "backup.delete": true, "backup.restore": true, "check.remove": true, "cyberpanel.box": true, "cyberpanel.site": true,
	"database.remove": true, "database.sql": true, "docker.images": true, "docker.remove": true, "docker.restore": true, "docker.stop": true,
	"db.restore": true, "db.sql": true, "db.mongo": true, "domain.remove": true, "run.stop": true, "run.logs": true,
	"mail.restore": true, "mail.alias": true, "mail.box": true, "mail.domain": true, "mail.queue": true, "plan.delete": true,
	"server.manage": true, "server.reboot": true, "server.unprotect": true, "env.restore": true, "file.delete": true, "product.delete": true,
}

// admit is the check in front of every route.
func (p *Panel) admit(ctx context.Context, pat string, r *http.Request) error {
	if limitOf(ctx) == 0 {
		return nil
	}
	if sid := r.PathValue("sid"); sid != "" {
		if p.reachesServer(ctx, sid) {
			return nil
		}
		if productDocker[pat] {
			if a, err := p.dockerOn(ctx, sid, r.PathValue("project")); err == nil && a != nil {
				return nil
			}
		}
		return errNotFound
	}
	if !limitedRoute[pat] {
		return userErr(http.StatusForbidden, closedToLimited)
	}
	if id := r.PathValue("doid"); id != "" && !p.reachesLinked(ctx, "platform", id) {
		return errNotFound
	}
	return nil
}

// doFor is what somebody sees of DigitalOcean.
func (p *Panel) doFor(ctx context.Context) doData {
	d := p.doState()
	if limitOf(ctx) == 0 {
		return d
	}
	d.Apps = slices.DeleteFunc(slices.Clone(d.Apps), func(a DOApp) bool { return !p.reachesLinked(ctx, "platform", a.ID) })
	d.Databases = slices.DeleteFunc(slices.Clone(d.Databases), func(c DODatabase) bool { return !p.reachesLinked(ctx, "cluster", c.ID) })
	d.Droplets, d.Error = []Droplet{}, ""
	return d
}

// mayHear says whether a live event is for somebody. What the events without
// a check carry is only a number, which makes the page ask again.
func (p *Panel) mayHear(ctx context.Context, name string, e event) bool {
	if limitOf(ctx) == 0 {
		return true
	}
	var v struct {
		ID  any    `json:"id"`
		Who string `json:"who"`
	}
	switch e.Topic {
	case "server", "metrics":
		if json.Unmarshal(e.Data, &v) != nil {
			return false
		}
		id, _ := v.ID.(string)
		return p.reachesServer(ctx, id)
	case "job":
		var j Job
		if json.Unmarshal(e.Data, &j) != nil {
			return false
		}
		_, err := p.job(ctx, j.ID)
		return err == nil
	case "audit":
		return json.Unmarshal(e.Data, &v) == nil && v.Who == name
	}
	return e.Topic == "backup" || e.Topic == "do" || e.Topic == "domain" || e.Topic == "check"
}

// --- who is limited to what

type Limits struct {
	Servers  []string `json:"servers"`
	Products []int64  `json:"products"`
}

// inAudit leaves people what they did themselves: the entries of others name
// things that they may not know of.
func inAudit(ctx context.Context) string {
	if id := limitOf(ctx); id != 0 {
		return fmt.Sprintf("who=(SELECT name FROM users WHERE id=%d)", id)
	}
	return "1=1"
}

// readLimits gives nil for somebody without a limit. col is user_id or
// invite_id.
func (p *Panel) readLimits(ctx context.Context, col string) (map[int64]*Limits, error) {
	m := map[int64]*Limits{}
	_, err := rows(ctx, p.db, func(r *sql.Rows, _ *struct{}) error {
		var id int64
		var sv sql.NullString
		var pr sql.NullInt64
		if err := r.Scan(&id, &sv, &pr); err != nil {
			return err
		}
		l := m[id]
		if l == nil {
			l = &Limits{Servers: []string{}, Products: []int64{}}
			m[id] = l
		}
		if sv.Valid {
			l.Servers = append(l.Servers, sv.String)
		}
		if pr.Valid {
			l.Products = append(l.Products, pr.Int64)
		}
		return nil
	}, "SELECT "+col+",server_id,product_id FROM limits WHERE "+col+" IS NOT NULL ORDER BY id")
	return m, err
}

// limitsFor is what to show: people whose servers are all gone still have
// their limit, and see nothing.
func limitsFor(m map[int64]*Limits, id int64, limited bool) *Limits {
	if !limited {
		return nil
	}
	if l := m[id]; l != nil {
		return l
	}
	return &Limits{Servers: []string{}, Products: []int64{}}
}

func (p *Panel) checkLimits(ctx context.Context, l *Limits) (string, error) {
	if l == nil {
		return "all servers and products", nil
	}
	if len(l.Servers)+len(l.Products) == 0 {
		return "", userErr(400, "Pick at least one server or product.")
	}
	var names []string
	slices.Sort(l.Servers)
	slices.Sort(l.Products)
	l.Servers, l.Products = slices.Compact(l.Servers), slices.Compact(l.Products)
	for _, id := range l.Servers {
		sv, err := p.server(ctx, id)
		if err != nil {
			return "", userErr(400, "One of those servers isn't there any more.")
		}
		names = append(names, sv.Name)
	}
	for _, id := range l.Products {
		v, err := p.product(ctx, id)
		if err != nil {
			return "", userErr(400, "One of those products isn't there any more.")
		}
		names = append(names, v.Name)
	}
	return "only " + strings.Join(names, ", "), nil
}

func saveLimits(tx *sql.Tx, table, col string, id int64, l *Limits) error {
	if _, err := tx.Exec("DELETE FROM limits WHERE "+col+"=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE "+table+" SET limited=? WHERE id=?", l != nil, id); err != nil || l == nil {
		return err
	}
	for _, sv := range l.Servers {
		if _, err := tx.Exec("INSERT INTO limits("+col+",server_id) VALUES(?,?)", id, sv); err != nil {
			return err
		}
	}
	for _, v := range l.Products {
		if _, err := tx.Exec("INSERT INTO limits("+col+",product_id) VALUES(?,?)", id, v); err != nil {
			return err
		}
	}
	return nil
}
