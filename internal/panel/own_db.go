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

// Databases that the panel didn't make: backing them up, putting them back and
// changing them. Looking into them is in docker_db.go.

type OwnDB struct {
	ID       int64  `json:"id"`
	ServerID string `json:"serverId"`
	Server   string `json:"server"`
	Place    string `json:"place"` // docker/project/container or host/server
	Name     string `json:"name"`
	Engine   string `json:"engine"`
	Created  int64  `json:"-"`
}

func (d *OwnDB) label() string  { return d.Name + " on " + d.Server }
func (d *OwnDB) folder() string { return fmt.Sprintf("db-%s-%d-%d", d.ServerID, d.ID, d.Created) }

func (p *Panel) ownDB(ctx context.Context, id int64) (*OwnDB, error) {
	l, err := rows(ctx, p.db, func(r *sql.Rows, d *OwnDB) error {
		return r.Scan(&d.ID, &d.ServerID, &d.Server, &d.Place, &d.Name, &d.Engine, &d.Created)
	}, "SELECT o.id,o.server_id,s.name,o.place,o.name,o.engine,o.created_at FROM own_dbs o JOIN servers s ON s.id=o.server_id WHERE o.id=? AND "+inOwn(ctx, "o.id"), id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &l[0], nil
}

// ownRef is where the agent finds it, with the saved login if there is one.
func (p *Panel) ownRef(ctx context.Context, server, place, name string) (wire.DockerDBRef, error) {
	on := wire.DockerDBRef{Name: name}
	if c, ok := strings.CutPrefix(place, "host/"); ok {
		on.Host, on.Container = true, c
	} else if at, ok := strings.CutPrefix(place, "docker/"); ok {
		on.Project, on.Container, _ = strings.Cut(at, "/")
	}
	l, err := p.savedLogins(ctx, server, "")
	on.Login = l[place]
	return on, err
}

// handleOwnDB gives a database that was found on a server a number here.
func (p *Panel) handleOwnDB(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil {
		return err
	}
	in, err := decode[struct{ Container, Name string }](r)
	if err != nil {
		return err
	}
	l, err := p.dbLogins(r)
	if err != nil {
		return err
	}
	sv, found, err := p.listDBs(r, s, l)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(found, func(x wire.DockerDBServer) bool { return x.Container == in.Container })
	if i < 0 || !slices.ContainsFunc(found[i].Databases, func(d wire.DockerDBName) bool { return d.Name == in.Name }) {
		return userErr(http.StatusConflict, "That database isn't there any more.")
	}
	if found[i].Engine == "mongo" && slices.Contains([]string{"admin", "config", "local"}, in.Name) {
		return userErr(400, in.Name+" is MongoDB's own database. Back up the ones with your data.")
	}
	if !wire.PlainDB(in.Name) {
		return userErr(400, "The name of this database has characters that a backup can't handle.")
	}
	var id int64
	if err := p.db.QueryRowContext(r.Context(), `INSERT INTO own_dbs(server_id,place,name,engine,created_at) VALUES(?,?,?,?,?)
		ON CONFLICT DO UPDATE SET engine=excluded.engine RETURNING id`, sv.ID, dbPlaces(r)+in.Container, in.Name, found[i].Engine, now()).Scan(&id); err != nil {
		return err
	}
	d, err := p.ownDB(r.Context(), id)
	if err != nil {
		return err
	}
	return reply(w, d)
}

// --- backups

func (p *Panel) backupOwn(ctx context.Context, id int64, st *Store, keep wire.Keep, out func(wire.Progress)) (d *OwnDB, res wire.DBSaved, err error) {
	if d, err = p.ownDB(ctx, id); err != nil {
		return
	}
	on, err := p.ownRef(ctx, d.ServerID, d.Place, d.Name)
	if err != nil {
		return
	}
	done, err := p.turn(ctx, d.ServerID)
	if err != nil {
		return
	}
	defer done()
	sv, err := p.server(noLimit(ctx), d.ServerID)
	if err != nil {
		return
	}
	err = tooOld(sv, p.call(ctx, d.ServerID, wire.OpDBSave, wire.DBSave{Repo: st.repo(d.folder()), On: on, Keep: keep}, &res, progress(out)))
	return
}

// safetyOwn backs a database up before something that can't be undone, and
// gives that backup.
func (p *Panel) safetyOwn(ctx context.Context, d *OwnDB, why string, out func(wire.Progress)) (*Point, *Store, error) {
	last, err := p.points(ctx, "s.kind='db' AND s.app_id=?", d.ID)
	if err != nil {
		return nil, nil, err
	}
	stores, err := p.stores(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(stores) == 0 {
		return nil, nil, userErr(http.StatusConflict, "Add a backup destination first, so there is a way back.")
	}
	store := stores[0].ID
	if len(last) > 0 {
		store = last[0].StoreID
	}
	if err := p.backup(ctx, "db", d.ID, "", store, wire.Keep{}, why, out); err != nil {
		return nil, nil, err
	}
	if last, err = p.points(ctx, "s.kind='db' AND s.app_id=?", d.ID); err != nil {
		return nil, nil, err
	}
	return p.point(ctx, last[0].ID)
}

func previewOwnRestore(p *Panel, ctx context.Context, target string) (*Preview, error) {
	pt, _, d, err := p.ownPoint(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Restore " + d.label(), Type: d.Name, Verb: "Restore over the live database", TwoFA: true,
		Goes: []string{"Everything in " + d.Name + " as it is now, replaced by the backup of " + when(pt.At)},
		Notes: []string{"A fresh backup is made first; if that fails, nothing changes.",
			"What an app writes between that backup and the end of the restore is lost, so stop the app first if it is busy.", "The backup is loaded next to the live database before that is touched, so the server needs disk space for both."}}
	switch d.Engine {
	case "mysql":
		pv.Notes = append(pv.Notes, "The database is empty for as long as loading takes. Apps show errors until then.")
	case "pg":
		pv.Notes = append(pv.Notes, "Connections to the database are cut at the end, for a moment.")
	}
	return pv, p.ownBlock(ctx, d, pv)
}

func (p *Panel) ownBlock(ctx context.Context, d *OwnDB, pv *Preview) error {
	sv, err := p.server(noLimit(ctx), d.ServerID)
	if err != nil {
		return err
	}
	stores, err := p.stores(ctx)
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		pv.Block = err.Error()
	} else if !sv.Online {
		pv.Block = sv.Name + " is offline."
	} else if len(stores) == 0 {
		pv.Block = "Add a backup destination first, so there is a way back."
	}
	return nil
}

func (p *Panel) ownPoint(ctx context.Context, target string) (*Point, *Store, *OwnDB, error) {
	pt, st, err := p.point(ctx, targetID(target))
	if err != nil {
		return nil, nil, nil, err
	}
	if pt.Kind != "db" || pt.Detail.Own == nil {
		return nil, nil, nil, errNotFound
	}
	d, err := p.ownDB(ctx, pt.AppID)
	if err == errNotFound {
		err = userErr(http.StatusConflict, "The server of this database was removed from the panel. Restore the backup as a new database, from the Databases tab of a server.")
	}
	return pt, st, d, err
}

func runOwnRestore(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	pt, st, d, err := p.ownPoint(ctx, target)
	if err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "restore-backup", Title: "Restore " + d.label() + " to " + when(pt.At), ServerID: d.ServerID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		was, undo, err := p.safetyOwn(ctx, d, "before a restore", out)
		if err != nil {
			return err
		}
		return p.loadOwn(ctx, d.ServerID, d.Place, d.Name, pt, st, &wire.SnapshotRef{Repo: undo.repo(was.folder), Snapshot: was.Snapshot}, out)
	})
}

// loadOwn puts a backup into a database: over the live one when undo is set,
// or else a new one.
func (p *Panel) loadOwn(ctx context.Context, server, place, name string, pt *Point, st *Store, undo *wire.SnapshotRef, out func(wire.Progress)) error {
	on, err := p.ownRef(ctx, server, place, name)
	if err != nil {
		return err
	}
	done, err := p.turn(ctx, server)
	if err != nil {
		return err
	}
	defer done()
	return p.call(ctx, server, wire.OpDBLoad, wire.DBLoad{Repo: st.repo(pt.folder), Snapshot: pt.Snapshot, Engine: pt.Detail.Own.Engine, From: pt.Detail.Own.Name, On: on, Over: undo != nil, Undo: undo}, nil, progress(out))
}

// handleOwnRestore makes a new database from a backup, on any server that has
// the same kind.
func (p *Panel) handleOwnRestore(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil {
		return err
	}
	in, err := decode[struct {
		Backup          int64
		Container, Name string
	}](r)
	if err != nil {
		return err
	}
	pt, st, err := p.point(r.Context(), in.Backup)
	if err != nil {
		return err
	}
	if pt.Kind != "db" || pt.Detail.Own == nil {
		return userErr(400, "Pick the backup of a database.")
	}
	in.Name = strings.TrimSpace(in.Name)
	if !wire.PlainDB(in.Name) {
		return userErr(400, "Give the new database a name of up to 63 characters, without quotes, slashes or $.")
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	place := dbPlaces(r) + in.Container
	job, err := p.start(Job{Kind: "restore-backup", Title: "Restore " + pt.Name + " as " + in.Name + " on " + sv.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return tooOld(sv, p.loadOwn(ctx, sv.ID, place, in.Name, pt, st, nil, out))
	})
	if err != nil {
		return err
	}
	p.log(r, s, "backup.copy", sv.Name+", "+in.Container, in.Name+" from "+pt.Name+" of "+when(pt.At))
	return reply(w, job)
}

// --- changes. The target is "<number>:<statement>", or for MongoDB the change
// as JSON.

func (p *Panel) ownSQL(ctx context.Context, target string) (*OwnDB, wire.DockerDBSQL, *wire.Statement, error) {
	id, text, _ := strings.Cut(target, ":")
	q := wire.DockerDBSQL{SQL: strings.TrimSpace(text)}
	d, err := p.ownDB(ctx, targetID(id))
	if err != nil {
		return nil, q, nil, err
	}
	if q.On, err = p.ownRef(ctx, d.ServerID, d.Place, d.Name); err != nil {
		return nil, q, nil, err
	}
	if err := q.Validate(); err != nil {
		return nil, q, nil, userErr(400, sentence(err))
	}
	st, err := wire.OwnChange(d.Engine, q.SQL)
	if err != nil {
		return nil, q, nil, userErr(400, sentence(err))
	}
	return d, q, st, nil
}

func previewOwnSQL(p *Panel, ctx context.Context, target string) (*Preview, error) {
	d, q, st, err := p.ownSQL(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Change " + d.label(), Type: d.Name, Verb: "Run it", TwoFA: true,
		Notes: []string{"A fresh backup of the database is made first; if that fails, nothing is run.", "To undo it, restore that backup.", "The statement is kept in the activity log, so leave passwords out of it."}}
	if st.Dangerous {
		pv.Title, pv.Verb = "Dangerous: this removes or overwrites data of "+d.label(), "Run it anyway"
		pv.Type = dangerWord(st, d.Name)
	}
	if err := p.ownBlock(ctx, d, pv); err != nil || pv.Block != "" {
		return pv, err
	}
	pv.Goes = append(sqlEffect(d.Name, st, func(text string) (out wire.DBResult, err error) {
		ctx, cancel := context.WithTimeout(ctx, waitQuery)
		defer cancel()
		return out, p.within(ctx, waitQuery, d.ServerID, wire.OpDockerDBQuery, wire.DockerDBSQL{On: q.On, SQL: text}, &out)
	}), "The statement: "+cut(q.SQL, 2000))
	pv.Notes = append(sqlNotes(st), pv.Notes...)
	return pv, nil
}

func runOwnSQL(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	d, q, _, err := p.ownSQL(ctx, target)
	if err != nil {
		return nil, err
	}
	return p.changeOwn(d, s, wire.OpDBWrite, q)
}

func (p *Panel) changeOwn(d *OwnDB, s *session, op string, q any) (*Job, error) {
	return p.start(Job{Kind: "database", Title: "Change " + d.label(), ServerID: d.ServerID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		if _, _, err := p.safetyOwn(ctx, d, "before a change", out); err != nil {
			return err
		}
		return step(out, "Run", func(line func(string)) error {
			var res wire.DBResult
			if err := p.within(ctx, 10*time.Minute, d.ServerID, op, q, &res); err != nil {
				return err
			}
			line(fmt.Sprintf("Done in %d ms. Changed: %d", res.Ms, res.Changed))
			return nil
		})
	})
}

func (p *Panel) ownMongo(ctx context.Context, target string) (*OwnDB, wire.MongoWrite, error) {
	id, text, _ := strings.Cut(target, ":")
	var w wire.MongoWrite
	if err := json.Unmarshal([]byte(text), &w); err != nil {
		return nil, w, errNotFound
	}
	d, err := p.ownDB(ctx, targetID(id))
	if err != nil {
		return nil, w, err
	}
	if d.Engine != "mongo" {
		return nil, w, errNotFound
	}
	if w.On, err = p.ownRef(ctx, d.ServerID, d.Place, d.Name); err != nil {
		return nil, w, err
	}
	if err := w.Validate(); err != nil {
		return nil, w, userErr(400, sentence(err))
	}
	return d, w, nil
}

func previewOwnMongo(p *Panel, ctx context.Context, target string) (*Preview, error) {
	d, w, err := p.ownMongo(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Change " + d.label(), Type: d.Name, Verb: "Run it", TwoFA: true,
		Notes: []string{"A fresh backup of the database is made first; if that fails, nothing is run.", "To undo it, restore that backup.", "The change is kept in the activity log, so leave passwords out of it."}}
	if err := p.ownBlock(ctx, d, pv); err != nil || pv.Block != "" {
		return pv, err
	}
	var n int64
	if err := p.within(ctx, waitQuery, d.ServerID, wire.OpMongoCount, w, &n); err != nil { // also reads the JSON
		return nil, err
	}
	docs := roughly(n) + " documents of " + w.Table
	if n == 1 {
		docs = "1 document of " + w.Table
	}
	if f := strings.Join(strings.Fields(w.Filter), ""); f == "" || f == "{}" {
		docs = "ALL documents of " + w.Table + ", " + roughly(n) + " now"
	}
	switch w.Do {
	case "insert":
		pv.Goes = []string{"Nothing is removed: this adds to " + w.Table, "What is added: " + cut(w.Change, 2000)}
	case "drop":
		pv.Goes = []string{"The collection " + w.Table + " with its indexes and " + roughly(n) + " documents"}
	case "delete":
		pv.Goes = []string{docs, "The filter: " + cut(w.Filter, 2000)}
	case "update":
		pv.Goes = []string{"The old values in " + docs, "The filter: " + cut(w.Filter, 2000), "The change: " + cut(w.Change, 2000)}
	}
	if w.Do != "insert" {
		pv.Title, pv.Verb = "Dangerous: this removes or overwrites data of "+d.label(), "Run it anyway"
		pv.Type = strings.ToUpper(w.Do) + " " + w.Table
	}
	return pv, nil
}

func runOwnMongo(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	d, w, err := p.ownMongo(ctx, target)
	if err != nil {
		return nil, err
	}
	return p.changeOwn(d, s, wire.OpMongoWrite, w)
}

func dangerWord(st *wire.Statement, name string) string {
	verb, _, _ := strings.Cut(st.Verb, " ")
	if verb == "" {
		verb = "CHANGE"
	}
	if len(st.Tables) == 1 {
		name = strings.Trim(st.Tables[0], "`\"")
	}
	return verb + " " + name
}

func sqlNotes(st *wire.Statement) []string {
	if st.Cascade {
		return []string{"CASCADE also removes everything that depends on it, which isn't counted here."}
	}
	if st.Verb == "DELETE" {
		return []string{"Rows in other tables that are linked to these can go with them, which isn't counted here."}
	}
	return nil
}

func oneNumber(r wire.DBResult) (int64, bool) {
	if len(r.Rows) != 1 || len(r.Rows[0]) != 1 || r.Rows[0][0] == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(*r.Rows[0][0], 10, 64)
	return n, err == nil
}
