package wire

import (
	"fmt"
	"strings"
	"testing"
)

func TestReadStatement(t *testing.T) {
	const n = "SELECT count(*) FROM (SELECT 1 FROM "
	for _, x := range []struct {
		engine, sql string
		want        string // verb, tables, then what is said about it
		count       string
	}{
		{"mysql", "DROP TABLE IF EXISTS `a``b`, c", "DROP TABLE [`a``b` c] danger all", n + "`a``b`\n) AS n"},
		{"pg", `drop table only_me cascade;`, "DROP TABLE [only_me] danger all cascade", n + "only_me\n) AS n"},
		{"pg", `/* a /* b */ c */ TRUNCATE ONLY public."My Table", x`, `TRUNCATE [public."My Table" x] danger all`, n + `public."My Table"` + "\n) AS n"},
		{"mysql", "TRUNCATE orders # gone", "TRUNCATE [orders] danger all", n + "orders\n) AS n"},
		{"mysql", "DELETE FROM orders", "DELETE [orders] danger all", n + "orders\n) AS n"},
		{"mysql", "delete from orders where note = 'no; -- where' -- x", "DELETE [orders] danger", n + "orders\nwhere note = 'no; -- where'\n) AS n"},
		{"mysql", "DELETE FROM orders ORDER BY id LIMIT 5", "DELETE [orders] danger", n + "orders\nORDER BY id LIMIT 5\n) AS n"},
		{"pg", "DELETE FROM ONLY orders AS o WHERE o.id IN (SELECT id FROM x WHERE y) RETURNING *", "DELETE [orders] danger", n + "ONLY orders AS o\nWHERE o.id IN (SELECT id FROM x WHERE y)\n) AS n"},
		{"pg", "DELETE FROM a USING b WHERE a.id=b.id", "DELETE [] danger", ""},
		{"mysql", "DELETE a FROM a JOIN b ON a.id=b.id", "DELETE [] danger", ""},
		{"mysql", "UPDATE t SET a = (SELECT 1 FROM x WHERE 1)", "UPDATE [t] danger all", n + "t\n) AS n"},
		{"pg", "UPDATE t SET a=1 WHERE id=2", "UPDATE [t] danger", n + "t\nWHERE id=2\n) AS n"},
		{"pg", "UPDATE t SET a=1 FROM b WHERE id=2", "UPDATE [] danger", ""},
		{"pg", "UPDATE t SET a=E'it\\'s where' ", "UPDATE [t] danger all", n + "t\n) AS n"},
		{"pg", "WITH x AS (DELETE FROM a RETURNING *) SELECT * FROM x", " [] danger", ""},
		{"pg", "DO $x$ BEGIN DROP TABLE a; END $x$", " [] danger", ""},
		{"mysql", "CALL clean_up()", " [] danger", ""},
		{"mysql", "INSERT INTO a VALUES (1, 'DELETE')", "INSERT []", ""},
		{"mysql", "INSERT INTO a VALUES (1) ON DUPLICATE KEY UPDATE x=1", "INSERT [] danger", ""},
		{"mysql", "REPLACE INTO a VALUES (1)", "REPLACE [] danger", ""},
		{"pg", "CREATE TABLE a (id int REFERENCES b ON DELETE CASCADE)", "CREATE TABLE [] cascade", ""},
		{"pg", "CREATE OR REPLACE VIEW a AS SELECT 1", "CREATE OR REPLACE [] danger", ""},
		{"pg", "CREATE FUNCTION f() RETURNS void AS $$ DELETE FROM a; $$ LANGUAGE sql", "CREATE [] danger", ""},
		{"mysql", "ALTER TABLE a ADD COLUMN b INT", "ALTER TABLE [a]", ""},
		{"mysql", "ALTER TABLE a ADD b INT, DROP COLUMN c", "ALTER TABLE [a] danger", ""},
		{"pg", "ALTER TABLE a ALTER COLUMN b TYPE int", "ALTER TABLE [a] danger", ""},
		{"mysql", "DROP DATABASE shop", "refused", ""},
		{"mysql", "drop /* x */ schema shop", "refused", ""},
		{"mysql", "/*!50000 DROP DATABASE shop */", "refused", ""},
		{"mysql", "DELETE FROM a /*!50000 , b */", "refused", ""},
		{"pg", "ALTER ROLE shop PASSWORD 'x'", "refused", ""},
		{"mysql", "SET PASSWORD = 'x'", "refused", ""},
		{"mysql", "INSERT INTO a VALUES (1); DROP TABLE a", "refused", ""},
		{"pg", `INSERT INTO a VALUES ('\'); DROP TABLE a; --')`, "refused", ""}, // a backslash is nothing special there
		{"mysql", "DELETE FROM a WHERE b='", "refused", ""},
		{"mysql", " -- only this", "refused", ""},
		{"mysql", "DELETE", "DELETE [] danger", ""},
		{"mysql", "DELETE FROM", "DELETE [] danger", ""},
		{"mysql", "UPDATE", "UPDATE [] danger", ""},
		{"mysql", "UPDATE SET", "UPDATE [] danger", ""},
	} {
		got, count := "refused", ""
		if st, err := ReadStatement(x.engine, x.sql); err == nil {
			got = fmt.Sprintf("%s %v", st.Verb, st.Tables)
			for _, w := range []struct {
				on   bool
				word string
			}{{st.Dangerous, " danger"}, {st.Everything, " all"}, {st.Cascade, " cascade"}} {
				if w.on {
					got += w.word
				}
			}
			if len(st.Counts) > 0 {
				count = st.Counts[0].SQL
			}
		}
		if got != x.want || count != x.count {
			t.Errorf("%s\n got %q %q\nwant %q %q", x.sql, got, count, x.want, x.count)
		}
	}
}

func FuzzReadStatement(f *testing.F) {
	f.Add("DELETE FROM a WHERE b='x' LIMIT 1")
	f.Add("UPDATE ONLY t SET a=$$x$$ FROM b RETURNING *")
	f.Add("DROP TABLE a.b, `c` CASCADE")
	f.Fuzz(func(t *testing.T, s string) {
		for _, e := range []string{"mysql", "pg"} {
			if st, err := ReadStatement(e, s); err == nil && strings.HasPrefix(strings.ToUpper(s), "DROP") && !st.Dangerous {
				t.Fatalf("%q isn't dangerous", s)
			}
		}
	})
}
