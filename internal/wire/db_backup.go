package wire

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Backing up, restoring and changing a database that runs in a container or on
// the server itself.
const (
	OpDBSave     = "db.save"
	OpDBLoad     = "db.load"
	OpDBWrite    = "db.write"
	OpMongoWrite = "db.mongo"
	OpMongoCount = "docker.db.count" // only reads
)

// A name that needs no thought in SQL, in a file name or on a command line.
var plainDB = regexp.MustCompile("^[^\\x00-\\x1f\\x7f\"'`\\\\/$-][^\\x00-\\x1f\\x7f\"'`\\\\/$]{0,62}$")

// PlainDB says whether a database can be backed up and made under this name.
func PlainDB(n string) bool { return plainDB.MatchString(n) && strings.TrimSpace(n) == n }

type DBSave struct {
	Repo Repo        `json:"repo"`
	On   DockerDBRef `json:"on"`
	Keep Keep        `json:"keep"`
}

type DBSaved struct {
	BackupResult
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

// DBLoad puts the backup of a database into On. With Over set it takes the
// place of the one that is there; without, On is new. Undo is a backup of what
// is there now, for when that goes wrong halfway.
type DBLoad struct {
	Repo     Repo         `json:"repo"`
	Snapshot string       `json:"snapshot"`
	Engine   string       `json:"engine"`
	From     string       `json:"from"` // what the database was called
	On       DockerDBRef  `json:"on"`
	Over     bool         `json:"over"`
	Undo     *SnapshotRef `json:"undo,omitempty"`
}

func (l DBLoad) Validate() error {
	if err := l.On.Validate(); err != nil {
		return err
	}
	if !ValidSnapshot(l.Snapshot) || l.Undo != nil && !ValidSnapshot(l.Undo.Snapshot) || !PlainDB(l.From) {
		return errors.New("bad backup")
	}
	if !PlainDB(l.On.Name) {
		return errors.New("a database name can have up to 63 characters, without quotes, slashes or $")
	}
	return nil
}

// MongoWrite changes the documents that Filter matches. Filter and Change are
// JSON as MongoDB's own tools write it.
type MongoWrite struct {
	On     DockerDBRef `json:"on"`
	Table  string      `json:"table"`
	Do     string      `json:"do"` // update, delete, insert or drop
	Filter string      `json:"filter"`
	Change string      `json:"change"`
}

func (w MongoWrite) Validate() error {
	if err := w.On.Validate(); err != nil {
		return err
	}
	if w.Table == "" || len(w.Table) > 200 || strings.ContainsAny(w.Table, "$\x00") || strings.HasPrefix(w.Table, "system.") {
		return errors.New("pick a collection")
	}
	if len(w.Filter) > 20000 || len(w.Change) > 1<<20 {
		return errors.New("that is too long")
	}
	switch w.Do {
	case "update", "insert", "delete", "drop":
	default:
		return errors.New("pick what to do")
	}
	if (w.Do == "update" || w.Do == "insert") && strings.TrimSpace(w.Change) == "" {
		return errors.New("write what to change")
	}
	if (w.Do == "update" || w.Do == "delete") && strings.TrimSpace(w.Filter) == "" {
		return errors.New("write a filter that says which documents; {} means all of them")
	}
	return nil
}

// OwnChange looks at a statement that would run with an administrator's
// rights, on a database that the panel didn't make. Only what changes tables
// and their rows is run there.
func OwnChange(engine, text string) (*Statement, error) {
	st, err := ReadStatement(engine, text)
	if err != nil {
		return nil, err
	}
	t, err := sqlTokens(engine, text)
	if err != nil {
		return nil, err
	}
	has := func(words ...string) bool {
		return slices.ContainsFunc(t, func(x sqlToken) bool { return slices.Contains(words, x.up) })
	}
	switch st.Verb {
	case "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REPLACE", "RENAME", "ALTER TABLE", "ALTER INDEX", "ALTER VIEW", "ALTER SEQUENCE",
		"DROP TABLE", "DROP TABLES", "DROP VIEW", "DROP INDEX", "DROP SEQUENCE", "DROP TRIGGER", "CREATE TABLE", "CREATE INDEX", "CREATE VIEW", "CREATE SEQUENCE":
	case "CREATE OR REPLACE":
		if !has("VIEW") || has("FUNCTION", "PROCEDURE", "TRIGGER", "RULE", "LANGUAGE") {
			return nil, errors.New("functions and triggers can't be made here; use the database's own tools for that")
		}
	default:
		return nil, errors.New("only INSERT, UPDATE, DELETE, TRUNCATE, and CREATE, ALTER or DROP of a table, index, view or sequence work here")
	}
	if engine == "pg" { // its own tables, which an administrator could write to
		for i, x := range t {
			n := strings.ToLower(text[x.from:x.to])
			if x.name {
				n = unquoted(text, x)
			}
			if strings.HasPrefix(n, "pg_") && (i+1 == len(t) || t[i+1].up != "(") {
				return nil, errors.New("this reaches into PostgreSQL's own tables, so it isn't run here")
			}
		}
	}
	if engine == "mysql" && has("DIRECTORY", "FEDERATED", "CONNECTION", "OUTFILE", "DUMPFILE") {
		return nil, errors.New("this can reach files or other servers, so it isn't run here")
	}
	return st, nil
}

// Calls names the functions in a statement.
func Calls(engine, text string) ([]string, error) {
	t, err := sqlTokens(engine, text)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for i := 0; i+1 < len(t); i++ {
		switch x := t[i]; {
		case engine == "pg" && x.up == "U" && t[i+1].up == "&":
			return nil, errors.New(`write names without U&"..."`)
		case t[i+1].up != "(":
		case x.name:
			out = append(out, unquoted(text, x))
		case x.up != "" && wordByte(x.up[0]):
			out = append(out, strings.ToLower(x.up))
		}
	}
	if engine == "mysql" && slices.ContainsFunc(out, func(f string) bool { return strings.EqualFold(f, "load_file") }) {
		return nil, errors.New("LOAD_FILE reads files of the server, so it isn't run here")
	}
	return out, nil
}

// Qualifiers are the names in a statement that stand before a dot.
func Qualifiers(engine, text string) []string {
	t, _ := sqlTokens(engine, text)
	var out []string
	for i := 0; i+1 < len(t); i++ {
		if t[i+1].up != "." {
			continue
		}
		if t[i].name {
			out = append(out, unquoted(text, t[i]))
		} else if t[i].up != "" {
			out = append(out, strings.ToLower(text[t[i].from:t[i].to]))
		}
	}
	return out
}

func unquoted(text string, x sqlToken) string {
	q := text[x.from : x.from+1]
	return strings.ReplaceAll(text[x.from+1:x.to-1], q+q, q)
}
