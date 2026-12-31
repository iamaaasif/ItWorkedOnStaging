package panel

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Messages about apps that were updated, wherever the update came from. App
// Platform is asked, and the agents tell about the apps on servers. Unlike an
// alert, such a message is about one moment, so it's sent once.

// piece of news about an app. about tells the apps apart.
type piece struct {
	about, title, text, link string
	bad                      bool
}

func (p *Panel) tell(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, n piece) error {
	_, err := db.ExecContext(ctx, "INSERT INTO news(at,about,bad,title,text,link) VALUES(?,?,?,?,?,?)", now(), n.about, n.bad, n.title, n.text, n.link)
	return err
}

// plain makes one line of text that others wrote, such as a commit message.
func plain(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, s)
	return cut(strings.Join(strings.Fields(s), " "), most)
}

// commitText is what changed and who made it.
func commitText(branch, sha, message, author string) string {
	out := []string{}
	if branch = plain(branch, 100); branch != "" {
		out = append(out, "Branch "+branch)
	}
	if message, _, _ = strings.Cut(strings.TrimSpace(message), "\n"); plain(message, 200) != "" {
		out = append(out, "“"+plain(message, 200)+"”")
	}
	if author = plain(author, 100); author != "" {
		out = append(out, "by "+author)
	}
	if sha = plain(sha, 64); sha != "" {
		out = append(out, "("+sha[:min(8, len(sha))]+")")
	}
	return strings.Join(out, " ")
}

// sendNews sends what is new, all in one message.
func (p *Panel) sendNews(ctx context.Context) error {
	type row struct {
		id          int64
		title, text string
		bad         bool
	}
	l, err := rows(ctx, p.db, func(r *sql.Rows, v *row) error { return r.Scan(&v.id, &v.title, &v.text, &v.bad) },
		"SELECT id,title,text,bad FROM news WHERE told=0 AND at>? ORDER BY id LIMIT 10", now()-day)
	if err != nil || len(l) == 0 {
		return err
	}
	n, err := p.notifySettings(ctx)
	if err != nil {
		return err
	}
	subject, text := l[0].title, ""
	for _, v := range l {
		mark := "🔵 "
		if v.bad {
			mark = "🔴 "
		}
		text += mark + v.title + "\n" + v.text + "\n"
	}
	if len(l) > 1 {
		subject += fmt.Sprintf(" and %d more", len(l)-1)
	}
	if !n.empty() {
		if err := n.send(ctx, subject, text); err != nil {
			return fmt.Errorf("message about an update not sent: %w", err) // tried again next time
		}
	}
	_, err = p.db.ExecContext(ctx, "UPDATE news SET told=1 WHERE id<=?", l[len(l)-1].id)
	return err
}

// newsAlerts shows updates that went wrong for a day, or until the next one.
// They are warnings, because errors would be sent a second time.
func (p *Panel) newsAlerts(ctx context.Context) ([]Alert, error) {
	if limitOf(ctx) != 0 {
		return nil, nil
	}
	return rows(ctx, p.db, func(r *sql.Rows, a *Alert) error {
		a.Level = "warning"
		return r.Scan(&a.Title, &a.Text, &a.Link)
	}, "SELECT title,text,link FROM news n WHERE bad=1 AND at>? AND NOT EXISTS (SELECT 1 FROM news WHERE about=n.about AND id>n.id)", now()-day)
}

// --- App Platform

func (d *DODeployment) over() bool {
	return slices.Contains([]string{"ACTIVE", "SUPERSEDED", "ERROR", "CANCELED"}, d.Phase)
}

// mark changes when an app gets a deploy or one of them is over.
func (a *DOApp) mark() string {
	s := a.LastDeploy
	for _, d := range []*DODeployment{a.Active, a.InProgress, a.Pending} {
		if s += "|"; d != nil {
			s += d.ID
		}
	}
	return s
}

// watchDeploys looks for deploys that went live or failed since the last time.
// DigitalOcean's list of apps doesn't say so for failed ones, so apps where
// something moved are asked about their deploys.
func (p *Panel) watchDeploys(ctx context.Context, c doClient, apps []DOApp) error {
	if p.do.marks == nil {
		p.do.marks = map[string]string{}
	}
	for _, a := range apps {
		if !reUUID.MatchString(a.ID) || p.do.marks[a.ID] == a.mark() {
			continue
		}
		var got struct{ Deployments []DODeployment }
		if err := c.do(ctx, "GET", "/v2/apps/"+a.ID+"/deployments?per_page=10", nil, &got); err != nil {
			return err
		}
		if err := p.noteDeploys(ctx, a, got.Deployments); err != nil {
			return err
		}
		// One that still runs is asked for again.
		delete(p.do.marks, a.ID)
		if !slices.ContainsFunc(got.Deployments, func(d DODeployment) bool { return !d.over() }) {
			p.do.marks[a.ID] = a.mark()
		}
	}
	return nil
}

func (p *Panel) noteDeploys(ctx context.Context, a DOApp, l []DODeployment) error {
	known, err := rows(ctx, p.db, func(r *sql.Rows, s *string) error { return r.Scan(s) }, "SELECT deployment FROM do_deploys WHERE app_id=?", a.ID)
	if err != nil {
		return err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	fresh := []piece{}
	for _, d := range slices.Backward(l) { // oldest first
		if !d.over() || slices.Contains(known, d.ID) {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO do_deploys(app_id,deployment) VALUES(?,?)", a.ID, d.ID); err != nil {
			return err
		}
		if len(known) == 0 { // the panel sees this app for the first time
			continue
		}
		if n, ok := deployNews(a, d); ok {
			if err := p.tell(ctx, tx, n); err != nil {
				return err
			}
			fresh = append(fresh, n)
		}
	}
	if len(known) == 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO do_deploys(app_id,deployment) VALUES(?,'')", a.ID); err != nil {
			return err
		}
	}
	for _, id := range known { // too old to be listed again
		if id != "" && len(l) > 0 && !slices.ContainsFunc(l, func(d DODeployment) bool { return d.ID == id }) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM do_deploys WHERE app_id=? AND deployment=?", a.ID, id); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, n := range fresh {
		what := "appplatform.live"
		if n.bad {
			what = "appplatform.failed"
		}
		p.audit(ctx, "DigitalOcean", "", what, plain(a.Spec.Name, 100), n.text)
	}
	return nil
}

func deployNews(a DOApp, d DODeployment) (piece, bool) {
	name := plain(a.Spec.Name, 100)
	n := piece{about: "platform:" + a.ID, link: "/platform/" + a.ID}
	switch d.Phase {
	case "ACTIVE":
		if slices.Contains([]string{"MAINTENANCE", "AUTOSCALED", "UPDATE_DATABASE_TRUSTED_SOURCES"}, d.Details.Type) || d.Details.User.Name == "RESTART" {
			return n, false // the same code as before
		}
		n.title = name + " was updated on App Platform"
	case "ERROR":
		n.title, n.bad = "The update of "+name+" on App Platform failed", true
	default: // somebody stopped it, or a newer one took its place
		return n, false
	}
	if g := d.Details.Push; g.SHA != "" || g.Message != "" {
		n.text = commitText(cmp.Or(g.Bitbucket.Branch, g.GitHub.Branch, g.GitLab.Branch), g.SHA, g.Message, cmp.Or(g.Author, g.Username))
	} else {
		n.text = plain(d.Cause, 300)
	}
	if n.text != "" {
		n.text += ". "
	}
	if n.bad {
		n.text += "The version from before keeps running, if there was one. The log is at "
	} else {
		n.text += "It is live. More at "
	}
	n.text += "https://cloud.digitalocean.com/apps/" + a.ID
	return n, true
}

// --- apps on servers

// appUpdated takes what an agent noticed. Any text in it may come from a
// server that somebody took over.
func (p *Panel) appUpdated(ctx context.Context, server string, u wire.AppUpdate) error {
	var on string
	if err := p.db.QueryRowContext(ctx, "SELECT name FROM servers WHERE id=?", server).Scan(&on); err != nil {
		return err
	}
	var lately int
	if err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM news WHERE at>? AND substr(about,1,?)=?", now()-3600, len(server)+5, "run:"+server+":").Scan(&lately); err != nil {
		return err
	}
	if lately >= 30 { // nobody deploys that often
		return nil
	}
	names := []string{}
	for _, a := range u.Apps[:min(5, len(u.Apps))] {
		if a = plain(a, 60); a != "" {
			names = append(names, a)
		}
	}
	if len(names) == 0 {
		return nil
	}
	name, was := strings.Join(names, ", "), "was"
	if len(names) > 1 {
		was = "were"
	}
	n := piece{about: "run:" + server + ":" + plain(u.Dir, 300), link: "/servers/" + server + "/running", text: commitText(u.Branch, u.Commit, u.Message, u.Author)}
	if n.text == "" && u.Commit == "" {
		n.text = "Its files in " + plain(u.Dir, 200) + " changed"
	}
	n.text += ". "
	what := "run.updated"
	switch u.State {
	case wire.UpdateRuns:
		n.title, n.text = name+" "+was+" updated on "+on, n.text+"It runs."
	case wire.UpdateWaits:
		n.title, n.text = name+" "+was+" updated on "+on, n.text+"The new code is there, but the app hasn't been restarted, so the old version may still be running."
	case wire.UpdateBack:
		n.title, n.text = name+" runs again on "+on, n.text+"It had stopped after the update."
	case wire.UpdateStopped:
		n.title, n.text, n.bad = name+" "+was+" updated and then stopped on "+on, n.text+"Its log says why.", true
	case wire.UpdateCrashes:
		n.title, n.text, n.bad = name+" "+was+" updated on "+on+" and kept restarting", n.text+"Its log says why.", true
	default:
		return nil
	}
	if n.bad {
		what = "run.broken"
	}
	if err := p.tell(ctx, p.db, n); err != nil {
		return err
	}
	p.audit(ctx, on, "", what, name, "on "+on+". "+n.text)
	return nil
}
