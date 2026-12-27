package wire

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckRead(t *testing.T) {
	for _, c := range []struct{ engine, sql, calls string }{
		{"pg", `SELECT count(*), "Odd""Name" (1), public.f/* x */(2) FROM t WHERE a IN (1)`, `count Odd"Name f in`},
		{"pg", "SELECT 'set_config(1)', $$ INTO $$ -- INTO", ""},
		{"mysql", "SELECT `load`(1), share, LEFT(a, 2) FROM t", "load left"},
	} {
		got, err := CheckRead(c.engine, c.sql)
		want := strings.Fields(c.calls)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %q %v", c.sql, got, err)
		}
	}
	for _, c := range [][2]string{
		{"pg", "SELECT 1; DELETE FROM t"}, {"pg", "SELECT * INTO b FROM a"}, {"pg", "SELECT * FROM a FOR NO KEY UPDATE"}, {"pg", "SELECT * FROM a FOR SHARE"},
		{"pg", `SELECT U&"\0073et_config"('a','b',false)`}, {"pg", "SELECT 'a"},
		{"mysql", "SELECT 1 INTO OUTFILE '/tmp/x'"}, {"mysql", "SELECT 1 /*! INTO OUTFILE '/tmp/x' */"}, {"mysql", "SELECT LOAD_FILE('/etc/passwd')"}, {"mysql", "SELECT `load_file` ('/etc/passwd')"},
		{"mysql", "SELECT * FROM a LOCK IN SHARE MODE"},
	} {
		if _, err := CheckRead(c[0], c[1]); err == nil {
			t.Errorf("not refused: %s", c[1])
		}
	}
}
