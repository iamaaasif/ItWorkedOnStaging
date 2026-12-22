package wire

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Statement is what the panel understands of one SQL statement that changes
// something. It is there to warn and to stop, never to call something safe:
// what isn't understood counts as dangerous.
type Statement struct {
	Verb       string        // "DROP TABLE", "DELETE" and so on; "" if it isn't understood
	Tables     []string      // the tables that lose something, as written
	Dangerous  bool          // it removes or overwrites data or structure
	Everything bool          // every row of Tables goes
	Cascade    bool          // it says CASCADE
	Counts     []CountedRows // reads that tell how many rows it is about
}

// CountedRows counts what a statement is about. Total is set when that can be
// less than the whole table.
type CountedRows struct{ Table, SQL, Total string }

type sqlToken struct {
	up       string // in capitals; "" for text and quoted names
	from, to int
	name     bool // a quoted name
	depth    int
}

var dollarTag = regexp.MustCompile(`^\$(?:[A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*)?\$`)

func wordByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// sqlTokens splits a statement, leaving out comments.
func sqlTokens(engine, s string) ([]sqlToken, error) {
	pg := engine == "pg"
	open := errors.New("the statement has a quote or a comment that isn't closed")
	var out []sqlToken
	depth := 0
	for i := 0; i < len(s); {
		c, start := s[i], i
		rest := s[i:]
		switch {
		case strings.IndexByte(" \t\r\n\f\v", c) >= 0:
			i++
		case strings.HasPrefix(rest, "--") && (pg || len(rest) == 2 || rest[2] <= ' '), c == '#' && !pg:
			if n := strings.IndexByte(rest, '\n'); n >= 0 {
				i += n + 1
			} else {
				i = len(s)
			}
		case strings.HasPrefix(rest, "/*"):
			if !pg && (strings.HasPrefix(rest, "/*!") || strings.HasPrefix(rest, "/*M!")) {
				return nil, errors.New("comments that start with /*! are run by the database. Write that part without the comment")
			}
			level := 1
			for i += 2; level > 0; {
				switch {
				case i+1 >= len(s):
					return nil, open
				case s[i:i+2] == "*/":
					level--
					i += 2
				case pg && s[i:i+2] == "/*":
					level++
					i += 2
				default:
					i++
				}
			}
		case c == '\'' || c == '"' || c == '`' && !pg:
			slash := !pg && c != '`'
			if pg && c == '\'' && len(out) > 0 { // E'...'
				l := out[len(out)-1]
				slash = l.up == "E" && l.to == i
			}
			for i++; ; i++ {
				if i >= len(s) {
					return nil, open
				}
				if slash && s[i] == '\\' {
					i++
				} else if s[i] == c {
					if i+1 < len(s) && s[i+1] == c {
						i++
						continue
					}
					break
				}
			}
			i++
			out = append(out, sqlToken{from: start, to: i, name: c == '`' || pg && c == '"', depth: depth})
		case pg && c == '$' && dollarTag.MatchString(rest):
			tag := dollarTag.FindString(rest)
			n := strings.Index(rest[len(tag):], tag)
			if n < 0 {
				return nil, open
			}
			i += n + 2*len(tag)
			out = append(out, sqlToken{from: start, to: i, depth: depth})
		case wordByte(c):
			for i < len(s) && wordByte(s[i]) {
				i++
			}
			out = append(out, sqlToken{up: strings.ToUpper(s[start:i]), from: start, to: i, depth: depth})
		default:
			i++
			if c == ')' {
				depth--
			}
			out = append(out, sqlToken{up: string(c), from: start, to: i, depth: depth})
			if c == '(' {
				depth++
			}
		}
	}
	for len(out) > 0 && out[len(out)-1].up == ";" {
		out = out[:len(out)-1]
	}
	if slices.ContainsFunc(out, func(t sqlToken) bool { return t.up == ";" }) {
		return nil, errors.New("run one statement at a time")
	}
	if len(out) == 0 {
		return nil, errors.New("enter an SQL statement")
	}
	return out, nil
}

// ReadStatement looks at a statement before it is run. An error means it isn't
// run at all.
func ReadStatement(engine, text string) (*Statement, error) {
	t, err := sqlTokens(engine, text)
	if err != nil {
		return nil, err
	}
	at := func(i int) string {
		if i < len(t) {
			return t[i].up
		}
		return ""
	}
	has := func(words ...string) bool {
		return slices.ContainsFunc(t, func(x sqlToken) bool { return slices.Contains(words, x.up) })
	}
	st := &Statement{Dangerous: true, Cascade: has("CASCADE")}
	// next skips words that may stand in between.
	next := func(i int, words ...string) int {
		for slices.Contains(words, at(i)) && at(i) != "" {
			i++
		}
		return i
	}
	// table reads a name such as a.b, and gives the place after it.
	table := func(i int) (string, int) {
		start := i
		for i < len(t) && (t[i].name || t[i].up != "" && wordByte(t[i].up[0])) {
			i++
			if at(i) != "." {
				return text[t[start].from:t[i-1].to], i
			}
			i++
		}
		return "", start
	}
	tables := func(i int) {
		for {
			n, j := table(next(i, "ONLY"))
			if n == "" {
				return
			}
			st.Tables = append(st.Tables, n)
			if j = next(j, "*"); at(j) != "," {
				return
			}
			i = j + 1
		}
	}
	count := func(from, name string) {
		c := CountedRows{Table: name, SQL: "SELECT count(*) FROM (SELECT 1 FROM " + from + "\n) AS n"}
		if !st.Everything {
			c.Total = "SELECT count(*) FROM " + name
		}
		st.Counts = append(st.Counts, c)
	}
	// top finds a word outside brackets.
	top := func(from int, words ...string) int {
		for i := from; i < len(t); i++ {
			if t[i].depth == 0 && t[i].up != "" && slices.Contains(words, t[i].up) {
				return i
			}
		}
		return -1
	}

	switch first := at(0); first {
	case "DROP":
		i := next(1, "TEMPORARY", "MATERIALIZED", "FOREIGN")
		what := at(i)
		switch what {
		case "DATABASE", "SCHEMA", "USER", "ROLE", "OWNED", "GROUP", "SERVER", "TABLESPACE":
			return nil, errors.New("DROP " + what + " can't be run here. To remove a whole database use Remove on the app's Database tab, which backs it up first")
		}
		st.Verb = strings.TrimSpace("DROP " + what)
		if what == "TABLE" || what == "TABLES" || what == "VIEW" {
			tables(next(i+1, "IF", "EXISTS"))
		}
		if what == "TABLE" || what == "TABLES" {
			st.Everything = true
		}
	case "TRUNCATE":
		st.Verb, st.Everything = first, true
		tables(next(1, "TABLE"))
	case "DELETE", "UPDATE":
		st.Verb = first
		i := next(1, "LOW_PRIORITY", "QUICK", "IGNORE")
		end := len(t)
		if first == "DELETE" {
			if at(i) != "FROM" { // DELETE a, b FROM ... JOIN
				break
			}
			i++
		} else if end = top(i, "SET"); end < 0 {
			break
		}
		n, named := table(next(i, "ONLY"))
		if n == "" {
			break
		}
		after := i // where the conditions can start
		if first == "UPDATE" {
			after = end
		}
		last := len(t)
		if r := top(after, "RETURNING"); r >= 0 {
			last = r
		}
		tail := top(after, "WHERE", "ORDER", "LIMIT")
		if tail < 0 {
			tail = last
		}
		if first == "DELETE" {
			end = tail
		}
		if named > end { // a keyword where the name should be
			break
		}
		// With more than one table there is no simple count.
		if slices.ContainsFunc(t[i:end], func(x sqlToken) bool {
			return slices.Contains([]string{",", "JOIN", "USING", "PARTITION", "("}, x.up)
		}) || first == "UPDATE" && slices.ContainsFunc(t[end:tail], func(x sqlToken) bool { return x.depth == 0 && x.up == "FROM" }) {
			break
		}
		st.Tables = []string{n}
		st.Everything = top(after, "WHERE", "LIMIT") < 0
		source := text[t[i].from:t[end-1].to]
		if tail < last {
			source += "\n" + text[t[tail].from:t[last-1].to]
		}
		count(source, n)
	case "ALTER":
		i := next(1, "ONLINE", "IGNORE")
		what := at(i)
		switch what {
		case "USER", "ROLE", "GROUP", "DATABASE", "SCHEMA", "SYSTEM", "DEFAULT", "SERVER":
			return nil, errors.New("ALTER " + what + " can't be run here, since it could lock the app out of its database")
		}
		st.Verb = strings.TrimSpace("ALTER " + what)
		if what == "TABLE" {
			n, j := table(next(i+1, "IF", "EXISTS", "ONLY"))
			if n != "" {
				st.Tables = []string{n}
			}
			// Only adding something loses nothing.
			calm := at(j) == "ADD" && !has("DROP", "MODIFY", "CHANGE", "RENAME", "CONVERT", "TRUNCATE", "DISCARD", "EXCHANGE", "COALESCE", "REORGANIZE", "ENGINE", "SET", "TYPE", "REPLACE")
			for k := j; k < len(t); k++ {
				if t[k].depth == 0 && t[k].up == "ALTER" {
					calm = false
				}
			}
			st.Dangerous = !calm
		}
	case "INSERT", "CREATE":
		st.Verb = first
		what := at(next(1, "TEMPORARY", "TEMP", "UNIQUE", "UNLOGGED", "FULLTEXT", "SPATIAL", "RECURSIVE", "MATERIALIZED"))
		if first == "CREATE" {
			switch what {
			case "DATABASE", "SCHEMA", "USER", "ROLE", "GROUP", "SERVER", "TABLESPACE", "EVENT":
				return nil, errors.New("CREATE " + what + " can't be run here")
			case "TABLE", "INDEX", "VIEW", "SEQUENCE":
				st.Verb += " " + what
				st.Dangerous = has("REPLACE")
			}
			if has("REPLACE") {
				st.Verb = "CREATE OR REPLACE"
			}
			break
		}
		st.Dangerous = has("CONFLICT", "DUPLICATE", "DELETE")
	case "SET", "GRANT", "REVOKE", "REASSIGN", "LOCK", "UNLOCK", "FLUSH", "KILL", "SHUTDOWN", "BEGIN", "START", "COMMIT", "ROLLBACK", "XA":
		return nil, errors.New(first + " can't be run here")
	case "REPLACE", "RENAME", "MERGE", "LOAD", "COPY":
		st.Verb = first
	}
	if st.Everything && len(st.Counts) == 0 {
		for _, n := range st.Tables[:min(len(st.Tables), 5)] {
			count(n, n)
		}
	}
	return st, nil
}
