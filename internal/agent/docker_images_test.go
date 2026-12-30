package agent

import (
	"slices"
	"strings"
	"testing"
)

func TestSortImages(t *testing.T) {
	img := func(id string, at int64, tags ...string) imageInfo {
		return imageInfo{ID: id, Created: at, RepoTags: tags, RepoDigests: []string{"x@sha256:1"}}
	}
	l := sortImages([]imageInfo{
		img("api1", 1, "r.io:5000/api:1"), img("api2", 2, "r.io:5000/api:2"), img("api3", 3, "r.io:5000/api:3"), img("api4", 4, "r.io:5000/api:4"), img("api5", 5, "r.io:5000/api:5", "r.io:5000/api:latest"),
		img("migrate5", 5, "r.io:5000/migrate:5"), img("migrate4", 4, "r.io:5000/migrate:4"), img("api6", 6, "r.io:5000/api:6"), img("migrate2", 2, "r.io:5000/migrate:2"), img("web1", 1, "web:latest"), img("old", 1, "old:latest"), img("stopped", 1, "job:7"),
		{ID: "left", Created: 9}, {ID: "none", Created: 9, RepoTags: []string{"<none>:<none>"}, RepoDigests: []string{"<none>@<none>"}},
	}, map[string]bool{"api5": true, "web1": true, "stopped": true}, map[string]bool{"1": true})
	var go_ []string
	for _, x := range l {
		if x.Keep == "" {
			go_ = append(go_, x.ID)
		}
		if x.Local != (x.ID == "left" || x.ID == "none") {
			t.Errorf("%s: local %v", x.ID, x.Local)
		}
	}
	slices.Sort(go_)
	// 5 runs, 6 is about to, 4 and 3 are the two before it, 1 is in an app's history.
	if s := strings.Join(go_, " "); s != "api2 left migrate2 none old" {
		t.Fatal(s)
	}
}
