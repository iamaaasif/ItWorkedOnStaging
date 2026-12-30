package wire

import (
	"errors"
	"slices"
	"strings"
)

// Looking into a database that runs in a container, or on the server itself.
// All of these only read, so a watch-only agent answers them too.
const (
	OpHostDBs        = "host.db"
	OpDockerDBs      = "docker.db"
	OpDockerDBTables = "docker.db.tables"
	OpDockerDBRows   = "docker.db.rows"
	OpDockerDBQuery  = "docker.db.query"
)

// DBLogin is for a database that the agent can't open by itself. Source is the
// database a user belongs to: MongoDB keeps users in one, and a PostgreSQL user
// may only be let into one.
type DBLogin struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Source   string `json:"source"`
}

func (l *DBLogin) Validate() error {
	if l.User == "" || len(l.User) > 128 || len(l.Password) > 1024 || len(l.Source) > 64 || strings.ContainsAny(l.User+l.Password+l.Source, "\x00\r\n") {
		return errors.New("enter the database's user and password")
	}
	return nil
}

// DockerDBList asks which databases there are. Logins go by container, or by
// the name that OpHostDBs gives a database server.
type DockerDBList struct {
	Project string              `json:"project"`
	Logins  map[string]*DBLogin `json:"logins,omitempty"`
}

// DockerDBRef is one database of a container. Project is empty for a container
// that no compose file started. With Host set, Container is what OpHostDBs
// calls a database server that runs without Docker.
type DockerDBRef struct {
	Host      bool   `json:"host,omitempty"`
	Project   string `json:"project"`
	Container string `json:"container"`
	Name      string `json:"name"`

	Login *DBLogin `json:"login,omitempty"`
}

func (r DockerDBRef) Validate() error {
	if r.Host && (r.Container == "" || len(r.Container) > 200) {
		return errors.New("pick a database server")
	}
	if !r.Host && (r.Project != "" && !ValidProject(r.Project) || !ValidService(r.Container)) {
		return errors.New("that isn't the name of a container")
	}
	if r.Name == "" || len(r.Name) > 64 || strings.ContainsRune(r.Name, 0) {
		return errors.New("pick a database")
	}
	return nil
}

type DockerDBServer struct {
	Container string         `json:"container"`
	Service   string         `json:"service"`
	Engine    string         `json:"engine"` // pg, mysql or mongo
	Version   string         `json:"version"`
	Databases []DockerDBName `json:"databases"`
	Problem   string         `json:"problem"` // why it can't be looked at
	Locked    bool           `json:"locked"`  // it wants a login that the agent doesn't have
	Login     string         `json:"login"`   // the user saved in the panel, which fills this in
}

type DockerDBName struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// DockerDBRows and DockerDBSQL leave the login in Rows empty: the agent has it.
type DockerDBRows struct {
	On   DockerDBRef `json:"on"`
	Rows DBRows      `json:"rows"`
}

type DockerDBSQL struct {
	On  DockerDBRef `json:"on"`
	SQL string      `json:"sql"`
}

func (q DockerDBSQL) Validate() error {
	if err := q.On.Validate(); err != nil {
		return err
	}
	return validSQL(q.SQL)
}

// CheckRead refuses what a read-only session would still let through, and
// names the functions a statement calls, so that the database can be asked
// about them.
func CheckRead(engine, text string) (functions []string, err error) {
	t, err := sqlTokens(engine, text)
	if err != nil {
		return nil, err
	}
	for i, x := range t {
		next, before := "", ""
		if i > 0 {
			before = t[i-1].up
		}
		if i+1 < len(t) {
			next = t[i+1].up
		}
		switch {
		case x.up == "INTO":
			return nil, errors.New("INTO writes the result somewhere, and this can only read")
		case (x.up == "UPDATE" || x.up == "SHARE") && slices.Contains([]string{"FOR", "KEY", "IN"}, before):
			return nil, errors.New("this can only read, without locking rows")
		case engine == "pg" && x.up == "U" && next == "&":
			return nil, errors.New(`write names without U&"..."`)
		case next == "(" && x.name:
			q := text[x.from : x.from+1]
			functions = append(functions, strings.ReplaceAll(text[x.from+1:x.to-1], q+q, q))
		case next == "(" && x.up != "" && wordByte(x.up[0]):
			functions = append(functions, strings.ToLower(text[x.from:x.to]))
		}
	}
	if engine != "pg" && slices.ContainsFunc(functions, func(f string) bool { return strings.EqualFold(f, "load_file") }) {
		return nil, errors.New("LOAD_FILE reads files of the server, so it isn't run here")
	}
	return functions, nil
}
