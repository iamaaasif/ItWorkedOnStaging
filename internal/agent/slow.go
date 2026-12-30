package agent

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const (
	slowMost = 50   // statements of each order
	slowText = 2000 // characters of one
)

func dockerDBSlow(ctx context.Context, r wire.DockerDBRef) (*wire.DBSlow, error) {
	return inDB(ctx, r, looking[*wire.DBSlow]{sql: slowSQL, mongo: func(ctx context.Context, c *mongoConn) (*wire.DBSlow, error) { return c.slow(ctx, r.Name) }})
}

func (a *Agent) dbSlow(ctx context.Context, d wire.Database) (*wire.DBSlow, error) {
	ctx, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	c, done, err := a.openDB(ctx, d, true, readTime)
	if err != nil {
		return nil, err
	}
	defer done()
	return slowSQL(ctx, c, d.Engine)
}

func slowSQL(ctx context.Context, c *sql.Conn, engine string) (*wire.DBSlow, error) {
	if engine == "pg" {
		return slowPG(ctx, c)
	}
	return slowMySQL(ctx, c)
}

func slowRows(ctx context.Context, c *sql.Conn, out *wire.DBSlow, q string) error {
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v wire.DBSlowQuery
		if err := rows.Scan(&v.Query, &v.Calls, &v.Avg, &v.Max, &v.Total, &v.Rows, &v.Read, &v.Note); err != nil {
			return err
		}
		out.Queries = append(out.Queries, v)
	}
	return rows.Err()
}

func runningRows(ctx context.Context, c *sql.Conn, out *wire.DBSlow, q string) error {
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v wire.DBRunning
		if err := rows.Scan(&v.Query, &v.Secs, &v.User, &v.State); err != nil {
			return err
		}
		out.Running = append(out.Running, v)
	}
	return rows.Err()
}

func slowPG(ctx context.Context, c *sql.Conn) (*wire.DBSlow, error) {
	out := &wire.DBSlow{Running: []wire.DBRunning{}, Queries: []wire.DBSlowQuery{}}
	if err := runningRows(ctx, c, out, `SELECT left(query,2000), greatest(extract(epoch FROM clock_timestamp()-query_start),0)::float8, coalesce(usename,''),
		CASE WHEN state='idle in transaction' THEN 'finished, but its transaction is still open' WHEN wait_event_type='Lock' THEN 'waits for a lock' ELSE coalesce(state,'') END
		FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND state<>'idle' AND query_start IS NOT NULL ORDER BY query_start LIMIT 50`); err != nil {
		return nil, err
	}
	var schema string
	var newer, loaded bool
	err := c.QueryRowContext(ctx, `SELECT quote_ident(n.nspname), EXISTS (SELECT 1 FROM pg_attribute a JOIN pg_class k ON k.oid=a.attrelid WHERE k.relname='pg_stat_statements' AND k.relnamespace=n.oid AND a.attname='total_exec_time'),
		current_setting('shared_preload_libraries',true) IS NULL OR current_setting('shared_preload_libraries',true) LIKE '%pg_stat_statements%'
		FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_stat_statements'`).Scan(&schema, &newer, &loaded)
	const how = `PostgreSQL only keeps this with its extension pg_stat_statements. Add it to shared_preload_libraries in postgresql.conf, restart PostgreSQL, and run CREATE EXTENSION pg_stat_statements in this database.`
	switch {
	case errors.Is(err, sql.ErrNoRows):
		out.Missing = how
		return out, nil
	case err != nil:
		return nil, err
	}
	total, avg, most := "total_exec_time", "mean_exec_time", "max_exec_time"
	if !newer { // before PostgreSQL 13
		total, avg, most = "total_time", "mean_time", "max_time"
	}
	pick := func(by string) string {
		return `(SELECT queryid, userid FROM s ORDER BY ` + by + ` DESC LIMIT ` + strconv.Itoa(slowMost) + `)`
	}
	// The text of a statement is in a file, so the numbers are sorted first.
	err = slowRows(ctx, c, out, `WITH s AS MATERIALIZED (SELECT * FROM `+schema+`.pg_stat_statements(true) WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database()))
		SELECT left(query,2000), calls, `+avg+`, `+most+`, `+total+`, rows/greatest(calls,1), -1, '' FROM s WHERE (queryid,userid) IN (`+pick(total)+` UNION `+pick(avg)+`)`)
	var p *pq.Error
	if errors.As(err, &p) && p.Code == "55000" || err == nil && !loaded {
		out.Missing = "The extension pg_stat_statements is there, but PostgreSQL doesn't load it. Add it to shared_preload_libraries in postgresql.conf and restart PostgreSQL."
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Queries = slices.DeleteFunc(out.Queries, notTheirs)
	out.Source = "From pg_stat_statements, since its numbers were last reset."
	return out, nil
}

func slowMySQL(ctx context.Context, c *sql.Conn) (*wire.DBSlow, error) {
	out := &wire.DBSlow{Running: []wire.DBRunning{}, Queries: []wire.DBSlowQuery{}}
	if err := runningRows(ctx, c, out, `SELECT left(coalesce(info,''),2000), time, user, coalesce(state,'') FROM information_schema.processlist
		WHERE db=database() AND id<>connection_id() AND command NOT IN ('Sleep','Daemon') AND info IS NOT NULL ORDER BY time DESC LIMIT 50`); err != nil {
		return nil, err
	}
	var on bool
	if err := c.QueryRowContext(ctx, "SELECT @@performance_schema").Scan(&on); err != nil {
		return nil, err
	}
	if !on {
		out.Missing = "This server doesn't keep numbers about statements. Put performance_schema=ON under [mysqld] in its configuration and restart it. That takes some memory, so think twice on a small server."
		return out, nil
	}
	pick := func(by string) string {
		return `(SELECT digest_text, count_star, avg_timer_wait/1e9, max_timer_wait/1e9, sum_timer_wait/1e9, sum_rows_sent DIV count_star, sum_rows_examined DIV count_star, IF(sum_no_index_used>0,'reads without an index','')
			FROM performance_schema.events_statements_summary_by_digest WHERE schema_name=database() AND digest_text IS NOT NULL AND count_star>0 ORDER BY ` + by + ` DESC LIMIT ` + strconv.Itoa(slowMost) + `)`
	}
	err := slowRows(ctx, c, out, pick("sum_timer_wait")+` UNION `+pick("avg_timer_wait"))
	var m *mysql.MySQLError
	if errors.As(err, &m) && (m.Number == 1142 || m.Number == 1044) {
		out.Missing = "This login may not read the numbers about statements. An administrator's login may."
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Queries = slices.DeleteFunc(out.Queries, notTheirs)
	for i := range out.Queries {
		out.Queries[i].Query = clip(out.Queries[i].Query)
	}
	out.Source = "From performance_schema, since the database was last started."
	return out, nil
}

var reNotTheirs = regexp.MustCompile(`(?i)^\s*(SET|SHOW|BEGIN|START TRANSACTION|COMMIT|ROLLBACK|DISCARD)\b|pg_stat_statements|pg_stat_activity|performance_schema|information_schema`)

// notTheirs is for what connections and tools like this one send themselves.
func notTheirs(q wire.DBSlowQuery) bool { return reNotTheirs.MatchString(q.Query) }

func clip(s string) string {
	if r := []rune(s); len(r) > slowText {
		return string(r[:slowText]) + "…"
	}
	return s
}

// slow reads MongoDB's own log, where it notes what takes longer than its
// slowms. The last 1024 lines are in memory.
func (c *mongoConn) slow(ctx context.Context, db string) (*wire.DBSlow, error) {
	out := &wire.DBSlow{Running: []wire.DBRunning{}, Queries: []wire.DBSlowQuery{}}
	const rights = "The login may not see this. It needs the role clusterMonitor in MongoDB."
	r, err := c.run(ctx, "admin", bson.D{{Key: "currentOp", Value: 1}, {Key: "active", Value: true}, {Key: "ns", Value: bson.D{{Key: "$regex", Value: "^" + regexp.QuoteMeta(db) + `\.`}}}})
	if refusedMongo(err) {
		out.Missing = rights
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	ops, _ := r.Lookup("inprog").ArrayOK()
	l, err := ops.Values()
	if err != nil {
		return nil, err
	}
	for _, v := range l {
		d, _ := v.DocumentOK()
		ns, _ := d.Lookup("ns").StringValueOK()
		us, _ := d.Lookup("microsecs_running").AsInt64OK()
		text := ""
		for _, k := range []string{"command", "query"} {
			if q, ok := d.Lookup(k).DocumentOK(); ok && text == "" {
				var m map[string]any
				if b, err := bson.MarshalExtJSON(q, false, false); err == nil && json.Unmarshal(b, &m) == nil {
					text = mongoShape(m, false)
				}
			}
		}
		op, _ := d.Lookup("op").StringValueOK()
		out.Running = append(out.Running, wire.DBRunning{Query: clip(ns + " " + text), Secs: float64(us) / 1e6, State: op})
	}
	slices.SortFunc(out.Running, func(a, b wire.DBRunning) int { return cmp.Compare(b.Secs, a.Secs) })
	out.Running = out.Running[:min(len(out.Running), 50)]

	by := map[string]*mongoSlow{}
	add := func(q *mongoSlow) {
		o := by[q.Query]
		if o == nil {
			by[q.Query] = q
			return
		}
		o.Calls++
		o.Total += q.Total
		o.Max = max(o.Max, q.Max)
		o.Rows += q.Rows
		o.Read += q.Read
	}
	if c.newest < 9 { // up to 4.2 the log in memory is cut before it says how long something took
		found := false
		if err := c.each(ctx, db, bson.D{{Key: "find", Value: "system.profile"}, {Key: "sort", Value: bson.D{{Key: "millis", Value: -1}}}, {Key: "limit", Value: 1000}, {Key: "batchSize", Value: 100}}, func(d bson.Raw) bool {
			found = true
			if q := readProfile(d); q != nil {
				add(q)
			}
			return true
		}); err != nil && !refusedMongo(err) {
			return nil, err
		}
		if !found {
			out.Missing = "Before version 4.4, MongoDB only keeps this while its profiler is on. db.setProfilingLevel(1) in this database turns it on for what takes longer than 100 ms, and db.setProfilingLevel(0) off again."
			return out, nil
		}
		out.Source = "From this database's system.profile, which MongoDB's profiler fills."
	} else {
		r, err = c.run(ctx, "admin", bson.D{{Key: "getLog", Value: "global"}})
		if refusedMongo(err) {
			out.Missing = rights
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		lines, _ := r.Lookup("log").ArrayOK()
		all, err := lines.Values()
		if err != nil {
			return nil, err
		}
		for _, v := range all {
			s, _ := v.StringValueOK()
			if q := readSlow(s, db); q != nil {
				add(q)
			}
		}
		out.Source = "From the last lines of MongoDB's log, which notes what takes longer than 100 ms unless its slowms says otherwise. Faster ones aren't in it."
	}
	for _, q := range by {
		q.Avg = q.Total / float64(q.Calls)
		q.Rows /= q.Calls
		if q.Read >= 0 {
			q.Read /= q.Calls
		} else {
			q.Read = -1
		}
		out.Queries = append(out.Queries, wire.DBSlowQuery(*q))
	}
	slices.SortFunc(out.Queries, func(a, b wire.DBSlowQuery) int {
		return cmp.Or(cmp.Compare(b.Total, a.Total), strings.Compare(a.Query, b.Query))
	})
	out.Queries = out.Queries[:min(len(out.Queries), 2*slowMost)]
	return out, nil
}

// readProfile reads one document of system.profile.
func readProfile(d bson.Raw) *mongoSlow {
	ns, _ := d.Lookup("ns").StringValueOK()
	if strings.HasSuffix(ns, ".system.profile") {
		return nil
	}
	op, _ := d.Lookup("op").StringValueOK()
	ms, _ := d.Lookup("millis").AsInt64OK()
	n, _ := d.Lookup("nreturned").AsInt64OK()
	read, ok := d.Lookup("docsExamined").AsInt64OK()
	if !ok {
		read = -1
	}
	plan, _ := d.Lookup("planSummary").StringValueOK()
	m := map[string]any{}
	if q, ok := d.Lookup("command").DocumentOK(); ok {
		if b, err := bson.MarshalExtJSON(q, false, false); err == nil {
			_ = json.Unmarshal(b, &m)
		}
	}
	text := mongoShape(m, true)
	if op == "update" || op == "remove" {
		text = op + " " + text
	}
	return &mongoSlow{Query: clip(ns + " " + text), Calls: 1, Total: float64(ms), Max: float64(ms), Rows: n, Read: read, Note: planNote(plan)}
}

type mongoSlow wire.DBSlowQuery

func refusedMongo(err error) bool {
	var o *mongoError
	return errors.As(err, &o) && o.code == 13
}

func planNote(plan string) string {
	if strings.HasPrefix(plan, "COLLSCAN") {
		return "reads without an index"
	}
	return ""
}

// readSlow reads one line of the log.
func readSlow(s, db string) *mongoSlow {
	var v struct {
		Msg  string `json:"msg"`
		Attr struct {
			NS      string         `json:"ns"`
			Type    string         `json:"type"`
			Command map[string]any `json:"command"`
			Plan    string         `json:"planSummary"`
			Ms      float64        `json:"durationMillis"`
			Docs    *int64         `json:"docsExamined"`
			N       int64          `json:"nreturned"`
		} `json:"attr"`
	}
	if !strings.Contains(s, "Slow query") || json.Unmarshal([]byte(s), &v) != nil || v.Msg != "Slow query" || !strings.HasPrefix(v.Attr.NS, db+".") {
		return nil
	}
	a := v.Attr
	read := int64(-1)
	if a.Docs != nil {
		read = *a.Docs
	}
	text := mongoShape(a.Command, true)
	if a.Type != "command" && a.Type != "" {
		text = a.Type + " " + text
	}
	return &mongoSlow{Query: clip(a.NS + " " + text), Calls: 1, Total: a.Ms, Max: a.Ms, Rows: a.N, Read: read, Note: planNote(a.Plan)}
}

// aside are the parts of a command that say nothing about what it looks for.
var aside = []string{"lsid", "$db", "$clusterTime", "$readPreference", "$configServerState", "$replData", "txnNumber", "maxTimeMS", "ordered", "writeConcern", "readConcern", "apiVersion", "collation", "let", "$client", "shardVersion", "databaseVersion", "mayBypassWriteBlocking", "runtimeConstants", "maxTimeMSOpOnly"}

// mongoShape writes a command down in one line. Without its values, the runs of
// one statement look alike, and nobody's data is in the list.
func mongoShape(m map[string]any, hide bool) string {
	for _, k := range aside {
		delete(m, k)
	}
	var b strings.Builder
	var write func(v any, key string, hide bool)
	write = func(v any, key string, hide bool) {
		switch v := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if hide && len(keys) == 1 && slices.Contains([]string{"$oid", "$date", "$numberLong", "$numberDecimal", "$numberInt", "$numberDouble", "$uuid", "$binary", "$timestamp"}, keys[0]) {
				b.WriteString("?")
				return
			}
			b.WriteString("{")
			for i, k := range keys {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(k + ": ")
				write(v[k], k, hide && key != "sort")
			}
			b.WriteString("}")
		case []any:
			if hide && len(v) > 0 { // a list of values is one ?, whatever its length
				if _, parts := v[0].(map[string]any); !parts {
					b.WriteString("[?]")
					return
				}
			}
			b.WriteString("[")
			for i, x := range v {
				if i > 0 {
					b.WriteString(", ")
				}
				if i == 20 {
					b.WriteString("…")
					break
				}
				write(x, key, hide)
			}
			b.WriteString("]")
		default:
			if hide {
				b.WriteString("?")
				return
			}
			t, _ := json.Marshal(v)
			b.Write(t)
		}
	}
	// The command itself names its collection, which the reader has already.
	for _, k := range []string{"find", "aggregate", "count", "distinct", "findAndModify", "findandmodify", "update", "delete", "insert", "getMore", "mapReduce", "createIndexes"} {
		if _, ok := m[k]; ok {
			delete(m, k)
			b.WriteString(k + " ")
			break
		}
	}
	write(m, "", hide)
	return b.String()
}
