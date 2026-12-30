package agent

import (
	"strings"
	"testing"
)

func TestReadSlow(t *testing.T) {
	for _, x := range []struct{ line, want string }{
		{`{"t":{"$date":"x"},"s":"I","c":"COMMAND","msg":"Slow query","attr":{"type":"command","ns":"shop.people","command":{"find":"people","filter":{"name":"Secret","_id":{"$oid":"65a"},"l":{"$in":["a","b"]},"$or":[{"a":1},{"b":{"$date":"2026"}}]},"sort":{"n":-1},"lsid":{},"$db":"shop"},"planSummary":"COLLSCAN","docsExamined":20,"nreturned":4,"durationMillis":120}}`,
			`shop.people find {filter: {$or: [{a: ?}, {b: ?}], _id: ?, l: {$in: [?]}, name: ?}, sort: {n: -1}}`},
	} {
		q := readSlow(x.line, "shop")
		if q == nil {
			t.Fatalf("not read: %s", x.line)
		}
		if x.want != "" && q.Query != x.want {
			t.Errorf("\n got %s\nwant %s", q.Query, x.want)
		}
		if strings.Contains(q.Query, "ecret") || q.Total != 120 || q.Read != 20 || q.Rows != 4 || q.Note == "" {
			t.Errorf("%+v", q)
		}
		if readSlow(x.line, "sho") != nil || readSlow(x.line, "other") != nil {
			t.Error("another database's")
		}
	}
}
