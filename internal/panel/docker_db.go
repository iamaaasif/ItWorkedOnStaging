package panel

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Databases that run in Docker can be read, on a watch-only server too. The
// panel has no login for them: the agent goes in through the container.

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
	err = p.within(r.Context(), waitQuery, sv.ID, op, in, out)
	if err != nil && (strings.Contains(err.Error(), "watch-only") || strings.Contains(err.Error(), "doesn't know the operation")) {
		err = userErr(http.StatusConflict, "The agent on "+sv.Name+" is too old for this. Press Update agent on the server's page; that changes nothing else there.")
	}
	return sv, err
}

// dockerProject is the app in the address. A dash stands for the containers
// that no compose file started.
func dockerProject(r *http.Request) string {
	if n := r.PathValue("project"); n != "-" {
		return n
	}
	return ""
}

func dockerDBRef(r *http.Request) wire.DockerDBRef {
	q := r.URL.Query()
	return wire.DockerDBRef{Project: dockerProject(r), Container: q.Get("container"), Name: q.Get("name")}
}

func (p *Panel) handleDockerDBs(w http.ResponseWriter, r *http.Request, s *session) error {
	out := []wire.DockerDBServer{}
	if _, err := p.dockerRead(r, s, wire.OpDockerDBs, wire.DockerRef{Project: dockerProject(r)}, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleDockerDBTables(w http.ResponseWriter, r *http.Request, s *session) error {
	on, out := dockerDBRef(r), []wire.DBTable{}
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
	on := dockerDBRef(r)
	req := wire.DockerDBRows{On: on, Rows: wire.DBRows{Table: q.Get("table"), Offset: at, Sort: q.Get("sort"), Desc: q.Get("desc") == "1", Column: q.Get("column"), Find: q.Get("find")}}
	var out wire.DBResult
	sv, err := p.dockerRead(r, s, wire.OpDockerDBRows, req, &out)
	if err != nil {
		return err
	}
	if at == 0 {
		p.log(r, s, "database.read", sv.Name+", "+on.Container, on.Name+", "+req.Rows.Table)
	}
	return reply(w, out)
}

func (p *Panel) handleDockerDBQuery(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := admins(s); err != nil {
		return err
	}
	in, err := decode[struct{ SQL string }](r)
	if err != nil {
		return err
	}
	req := wire.DockerDBSQL{On: dockerDBRef(r), SQL: in.SQL}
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
