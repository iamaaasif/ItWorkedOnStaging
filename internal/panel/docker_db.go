package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Databases that run on a server can be read, in Docker and without, on a
// watch-only server too. The agent mostly gets in by itself. Where it can't,
// somebody enters a login, which is kept here and sent along with each request.

// dockerRead asks an agent about such a database. An agent from before this
// feature gives an answer that would send people the wrong way.
func (p *Panel) dockerRead(r *http.Request, s *session, op string, in, out any) (*Server, error) {
	if !s.canDestroy() {
		return nil, userErr(http.StatusForbidden, "Only owners and admins can look into databases.")
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return nil, err
	}
	return sv, tooOld(sv, p.within(r.Context(), waitQuery, sv.ID, op, in, out))
}

// tooOld replaces what an agent says about an operation it doesn't know.
func tooOld(sv *Server, err error) error {
	if err != nil && (strings.Contains(err.Error(), "watch-only") || strings.Contains(err.Error(), "doesn't know the operation")) {
		return userErr(http.StatusConflict, "The agent on "+sv.Name+" is too old for this. Press Update agent on the server's page; that changes nothing else there.")
	}
	return err
}

// dockerProject is the app in the address. A dash stands for the containers
// that no compose file started.
func dockerProject(r *http.Request) string {
	if n := r.PathValue("project"); n != "-" {
		return n
	}
	return ""
}

// onHost is for the addresses without a Docker app in them.
func onHost(r *http.Request) bool { return r.PathValue("project") == "" }

// dbPlaces names a container, or a database server without Docker, among the
// saved logins of a server.
func dbPlaces(r *http.Request) string {
	if onHost(r) {
		return "host/"
	}
	return "docker/" + dockerProject(r) + "/"
}

func (p *Panel) dbLogins(r *http.Request) (map[string]*wire.DBLogin, error) {
	return p.savedLogins(r.Context(), r.PathValue("sid"), dbPlaces(r))
}

// savedLogins are the logins of the places that start with a text, by the rest
// of their name.
func (p *Panel) savedLogins(ctx context.Context, server, start string) (map[string]*wire.DBLogin, error) {
	rows, err := p.db.QueryContext(ctx, "SELECT place,login FROM db_logins WHERE server_id=?", server)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*wire.DBLogin{}
	for rows.Next() {
		var place string
		var box []byte
		if err := rows.Scan(&place, &box); err != nil {
			return nil, err
		}
		n, ok := strings.CutPrefix(place, start)
		if !ok {
			continue
		}
		text, err := p.vault.open(box, "db_login:"+server+":"+place)
		if err != nil {
			return nil, err
		}
		l := &wire.DBLogin{}
		if err := json.Unmarshal([]byte(text), l); err != nil {
			return nil, err
		}
		out[n] = l
	}
	return out, rows.Err()
}

// dbRef is the database in the address, with its login if there is one.
func (p *Panel) dbRef(r *http.Request, s *session) (on wire.DockerDBRef, err error) {
	if err := admins(s); err != nil {
		return on, err
	}
	q := r.URL.Query()
	on = wire.DockerDBRef{Host: onHost(r), Project: dockerProject(r), Container: q.Get("container"), Name: q.Get("name")}
	l, err := p.dbLogins(r)
	on.Login = l[on.Container]
	return on, err
}

func (p *Panel) listDBs(r *http.Request, s *session, l map[string]*wire.DBLogin) (*Server, []wire.DockerDBServer, error) {
	op, out := wire.OpDockerDBs, []wire.DockerDBServer{}
	if onHost(r) {
		op = wire.OpHostDBs
	}
	sv, err := p.dockerRead(r, s, op, wire.DockerDBList{Project: dockerProject(r), Logins: l}, &out)
	for i := range out {
		out[i].Login = ""
		if x := l[out[i].Container]; x != nil {
			out[i].Login = x.User
		}
	}
	return sv, out, err
}

func (p *Panel) handleDockerDBs(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil {
		return err
	}
	l, err := p.dbLogins(r)
	if err != nil {
		return err
	}
	_, out, err := p.listDBs(r, s, l)
	if err != nil {
		return err
	}
	return reply(w, out)
}

// handleDBLogin keeps a login once it has worked.
func (p *Panel) handleDBLogin(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil {
		return err
	}
	in, err := decode[struct {
		Container string
		wire.DBLogin
	}](r)
	if err != nil {
		return err
	}
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	sv, l, err := p.listDBs(r, s, map[string]*wire.DBLogin{in.Container: &in.DBLogin})
	if err != nil {
		return err
	}
	i := slices.IndexFunc(l, func(x wire.DockerDBServer) bool { return x.Container == in.Container })
	if i < 0 {
		return errNotFound
	}
	if l[i].Problem != "" {
		return userErr(400, "That login doesn't work, so it wasn't saved: "+strings.TrimSuffix(l[i].Problem, ".")+".")
	}
	b, err := json.Marshal(in.DBLogin)
	if err != nil {
		return err
	}
	place := dbPlaces(r) + in.Container
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO db_logins(server_id,place,user,login) VALUES(?,?,?,?) ON CONFLICT DO UPDATE SET user=excluded.user,login=excluded.login",
		sv.ID, place, in.User, p.vault.seal(string(b), "db_login:"+sv.ID+":"+place)); err != nil {
		return err
	}
	p.log(r, s, "database.login", sv.Name+", "+in.Container, "saved the login of "+in.User)
	return reply(w, nil)
}

func (p *Panel) handleDBLoginForget(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil {
		return err
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	n := r.URL.Query().Get("container")
	if _, err := p.db.ExecContext(r.Context(), "DELETE FROM db_logins WHERE server_id=? AND place=?", sv.ID, dbPlaces(r)+n); err != nil {
		return err
	}
	p.log(r, s, "database.login", sv.Name+", "+n, "forgot the login")
	return reply(w, nil)
}

func (p *Panel) handleDockerDBTables(w http.ResponseWriter, r *http.Request, s *session) error {
	on, err := p.dbRef(r, s)
	if err != nil {
		return err
	}
	out := []wire.DBTable{}
	sv, err := p.dockerRead(r, s, wire.OpDockerDBTables, on, &out)
	if err != nil {
		return err
	}
	p.log(r, s, "database.open", sv.Name+", "+on.Container, on.Name)
	return reply(w, out)
}

func (p *Panel) handleDockerDBRows(w http.ResponseWriter, r *http.Request, s *session) error {
	q := r.URL.Query()
	at, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	on, err := p.dbRef(r, s)
	if err != nil {
		return err
	}
	req := wire.DockerDBRows{On: on, Rows: wire.DBRows{Table: q.Get("table"), Offset: at, Sort: q.Get("sort"), Desc: q.Get("desc") == "1", Column: q.Get("column"), Find: q.Get("find"), Filter: q.Get("filter")}}
	var out wire.DBResult
	sv, err := p.dockerRead(r, s, wire.OpDockerDBRows, req, &out)
	if err != nil {
		return err
	}
	if at == 0 {
		what := on.Name + ", " + req.Rows.Table
		if req.Rows.Filter != "" {
			what += ": " + cut(req.Rows.Filter, 500)
		}
		p.log(r, s, "database.read", sv.Name+", "+on.Container, what)
	}
	return reply(w, out)
}

func (p *Panel) handleDockerDBSlow(w http.ResponseWriter, r *http.Request, s *session) error {
	on, err := p.dbRef(r, s)
	if err != nil {
		return err
	}
	var out wire.DBSlow
	sv, err := p.dockerRead(r, s, wire.OpDockerDBSlow, on, &out)
	if err != nil {
		return err
	}
	p.log(r, s, "database.slow", sv.Name+", "+on.Container, on.Name)
	return reply(w, out)
}

func (p *Panel) handleDockerDBQuery(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ SQL string }](r)
	if err != nil {
		return err
	}
	on, err := p.dbRef(r, s)
	if err != nil {
		return err
	}
	req := wire.DockerDBSQL{On: on, SQL: in.SQL}
	if err := req.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	p.log(r, s, "database.query", sv.Name+", "+req.On.Container, req.On.Name+": "+cut(in.SQL, 500))
	var out wire.DBResult
	if _, err := p.dockerRead(r, s, wire.OpDockerDBQuery, req, &out); err != nil {
		return err
	}
	return reply(w, out)
}
