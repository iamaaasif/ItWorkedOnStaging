package panel

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const waitQuery = 45 * time.Second // the agent stops a query before this

// browse finds a database for someone who wants to look inside.
func (p *Panel) browse(r *http.Request, s *session) (*AppDatabase, *App, error) {
	if !s.canDestroy() {
		return nil, nil, userErr(http.StatusForbidden, "Only owners and admins can look into databases.")
	}
	d, a, err := p.databaseByID(r.Context(), r.PathValue("id"))
	if err == nil && a.Deleted != 0 {
		err = userErr(http.StatusConflict, a.Name+" is in the trash. Restore it first.")
	}
	return d, a, err
}

func (p *Panel) handleDBTables(w http.ResponseWriter, r *http.Request, s *session) error {
	d, a, err := p.browse(r, s)
	if err != nil {
		return err
	}
	out := []wire.DBTable{}
	if err := p.within(r.Context(), waitQuery, a.ServerID, wire.OpDBTables, d.wire(), &out); err != nil {
		return err
	}
	p.log(r, s, "database.open", a.Name, d.Name)
	return reply(w, out)
}

func (p *Panel) handleDBRows(w http.ResponseWriter, r *http.Request, s *session) error {
	d, a, err := p.browse(r, s)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	at, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	req := wire.DBRows{Database: d.wire(), Table: q.Get("table"), Offset: at, Sort: q.Get("sort"), Desc: q.Get("desc") == "1", Column: q.Get("column"), Find: q.Get("find")}
	var out wire.DBResult
	if err := p.within(r.Context(), waitQuery, a.ServerID, wire.OpDBRows, req, &out); err != nil {
		return err
	}
	if at == 0 {
		p.log(r, s, "database.read", a.Name, req.Table)
	}
	return reply(w, out)
}

// handleDBQuery runs a statement that can only read. The database itself sees
// to that: the session is read only.
func (p *Panel) handleDBQuery(w http.ResponseWriter, r *http.Request, s *session) error {
	d, a, err := p.browse(r, s)
	if err != nil {
		return err
	}
	in, err := decode[struct{ SQL string }](r)
	if err != nil {
		return err
	}
	req := wire.DBSQL{Database: d.wire(), SQL: in.SQL}
	if err := req.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	p.log(r, s, "database.query", a.Name, cut(in.SQL, 500))
	var out wire.DBResult
	if err := p.within(r.Context(), waitQuery, a.ServerID, wire.OpDBQuery, req, &out); err != nil {
		return err
	}
	return reply(w, out)
}

// cut shortens text without splitting a character.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// sqlTarget reads "database:statement".
func (p *Panel) sqlTarget(ctx context.Context, target string) (*AppDatabase, *App, wire.DBSQL, error) {
	id, sql, _ := strings.Cut(target, ":")
	d, a, err := p.databaseByID(ctx, id)
	if err != nil {
		return nil, nil, wire.DBSQL{}, err
	}
	req := wire.DBSQL{Database: d.wire(), SQL: strings.TrimSpace(sql)}
	if err := req.Validate(); err != nil {
		return nil, nil, req, userErr(400, sentence(err))
	}
	return d, a, req, nil
}

func previewSQL(p *Panel, ctx context.Context, target string) (*Preview, error) {
	d, a, q, err := p.sqlTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	st, err := wire.ReadStatement(d.Engine, q.SQL)
	if err != nil {
		return nil, userErr(400, sentence(err))
	}
	pv := &Preview{Title: "Change the database of " + a.Name, Type: d.Name, Verb: "Run it", TwoFA: true,
		Notes: []string{"A fresh backup of the app is made first; if that fails, nothing is run.", "To undo it, restore that backup.", "The statement is kept in the activity log, so leave passwords out of it."}}
	stores, err := p.stores(ctx)
	if err != nil {
		return nil, err
	}
	if st.Dangerous {
		verb, _, _ := strings.Cut(st.Verb, " ")
		if verb == "" {
			verb = "CHANGE"
		}
		pv.Title = "Dangerous: this removes or overwrites data of " + a.Name
		pv.Verb = "Run it anyway"
		pv.Type = verb + " " + d.Name
		if len(st.Tables) == 1 {
			pv.Type = verb + " " + strings.Trim(st.Tables[0], "`\"")
		}
	}
	if a.Protected && st.Dangerous {
		pv.Block = a.Name + " is protected, so nothing here can remove or overwrite its data. Remove the protection in its settings first, and put it back afterwards."
		return pv, nil
	}
	pv.Goes = append(p.sqlEffect(ctx, a, d, st), "The statement: "+cut(q.SQL, 2000))
	if st.Cascade {
		pv.Notes = append([]string{"CASCADE also removes everything that depends on it, which isn't counted here."}, pv.Notes...)
	} else if st.Verb == "DELETE" {
		pv.Notes = append([]string{"Rows in other tables that are linked to these can go with them, which isn't counted here."}, pv.Notes...)
	}
	if len(stores) == 0 {
		pv.Block = "Add a backup destination first, so there is a way back."
	}
	if a.Deleted != 0 {
		pv.Block = a.Name + " is in the trash. Restore it first."
	}
	return pv, nil
}

// sqlEffect says what a statement does to the data, in words and numbers. The
// counting is done in a read-only session.
func (p *Panel) sqlEffect(ctx context.Context, a *App, d *AppDatabase, st *wire.Statement) []string {
	ctx, cancel := context.WithTimeout(ctx, waitQuery)
	defer cancel()
	count := func(sql string) (int64, bool) {
		var out wire.DBResult
		if err := p.within(ctx, waitQuery, a.ServerID, wire.OpDBQuery, wire.DBSQL{Database: d.wire(), SQL: sql}, &out); err != nil || len(out.Rows) != 1 || len(out.Rows[0]) != 1 || out.Rows[0][0] == nil {
			return 0, false
		}
		n, err := strconv.ParseInt(*out.Rows[0][0], 10, 64)
		return n, err == nil
	}
	if st.Verb == "" {
		return []string{"The panel can't tell what this one does. It could remove anything in " + d.Name}
	}
	if !st.Dangerous {
		return []string{"Nothing is removed: this adds to " + d.Name}
	}
	var out []string
	for _, c := range st.Counts {
		n, ok := count(c.SQL)
		all := st.Everything
		if ok && c.Total != "" {
			total, known := count(c.Total)
			all = known && total == n && n > 0
		}
		rows := roughly(n) + " rows"
		if n == 1 {
			rows = "1 row"
		}
		which := rows + " of " + c.Table
		if all {
			which = "ALL rows of " + c.Table + ", " + roughly(n) + " now"
		}
		switch {
		case !ok && strings.HasPrefix(st.Verb, "DROP"):
			out = append(out, "The table "+c.Table+" with all its rows. They couldn't be counted")
		case !ok && all:
			out = append(out, "ALL rows of "+c.Table+". They couldn't be counted")
		case !ok:
			out = append(out, "Rows of "+c.Table+". They couldn't be counted")
		case strings.HasPrefix(st.Verb, "DROP"):
			out = append(out, "The table "+c.Table+" and its "+rows)
		case n == 0:
			out = append(out, "No rows of "+c.Table+" at the moment")
		case st.Verb == "UPDATE":
			out = append(out, "The old values in "+which)
		default:
			out = append(out, which)
		}
	}
	if more := len(st.Tables) - len(st.Counts); len(st.Counts) > 0 && more > 0 {
		out = append(out, fmt.Sprintf("%d more tables: %s", more, strings.Join(st.Tables[len(st.Counts):], ", ")))
	}
	if len(out) == 0 {
		out = []string{"Whatever this " + st.Verb + " removes or overwrites. It couldn't be counted"}
		if len(st.Tables) > 0 {
			out = []string{"Whatever this " + st.Verb + " removes or overwrites in " + strings.Join(st.Tables, ", ")}
		}
	}
	return out
}

// roughly keeps a preview the same while a busy table gets a few more rows.
func roughly(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	unit := int64(1)
	for n/unit >= 100 {
		unit *= 10
	}
	s := strconv.FormatInt((n+unit/2)/unit*unit, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return "about " + s
}

func runSQL(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	_, a, q, err := p.sqlTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.busy(ctx, a.ID); err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "database", Title: "Change the database of " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if err := p.safetyBackup(ctx, a, "before changing the database", out); err != nil {
				return err
			}
			return step(out, "Run", func(line func(string)) error {
				var res wire.DBResult
				if err := p.within(ctx, 10*time.Minute, a.ServerID, wire.OpDBChange, q, &res); err != nil {
					return err
				}
				line(fmt.Sprintf("Done in %d ms. Rows changed: %d", res.Ms, res.Changed))
				return nil
			})
		})
}
