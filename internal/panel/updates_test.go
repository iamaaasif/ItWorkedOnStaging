package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func (c *client) news() string {
	c.Helper()
	l, err := rows(c.Context(), c.p.db, func(r *sql.Rows, s *string) error { return r.Scan(s) }, "SELECT title||'. '||text FROM news ORDER BY id")
	if err != nil {
		c.Fatal(err)
	}
	return strings.Join(l, "\n")
}

func TestDeploysOnAppPlatform(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	app := map[string]any{"id": "a-1", "spec": map[string]any{"name": "shop"}}
	deploys := []any{}
	dep := func(id, phase, kind string) map[string]any {
		return map[string]any{"id": id, "phase": phase, "cause": "manual", "cause_details": map[string]any{"type": kind, "git_push": map[string]any{"bitbucket": map[string]any{"branch": "main"}, "commit_sha": "0123456789abcdef", "commit_author": "Ana", "commit_message": "Fix the [cart](https://evil.test)\n\nmore"}}}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v2/apps":
			_ = json.NewEncoder(w).Encode(map[string]any{"apps": []any{app}})
		case "/v2/apps/a-1/deployments":
			asked++
			_ = json.NewEncoder(w).Encode(map[string]any{"deployments": deploys})
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer s.Close()
	c := newPanel(t, func(c *Config) { c.DOBase = s.URL }).setup()
	if err := c.p.setSecret(t.Context(), "do_token", "good"); err != nil {
		t.Fatal(err)
	}
	poll := func(change func()) string {
		t.Helper()
		mu.Lock()
		change()
		mu.Unlock()
		if err := c.p.refreshDO(context.Background()); err != nil {
			t.Fatal(err)
		}
		return c.news()
	}
	if got := poll(func() { deploys = []any{dep("d-2", "ACTIVE", ""), dep("d-1", "ERROR", "")} }); got != "" {
		t.Fatalf("old deploys aren't news: %s", got)
	}
	n := asked
	if poll(func() {}); asked != n {
		t.Error("asked for deploys although nothing moved")
	}
	if got := poll(func() {
		app["in_progress_deployment"] = map[string]any{"id": "d-3"}
		deploys = append([]any{dep("d-3", "BUILDING", "DEPLOY_ON_PUSH")}, deploys...)
	}); got != "" {
		t.Fatalf("not over yet: %s", got)
	}
	got := poll(func() { delete(app, "in_progress_deployment"); deploys[0] = dep("d-3", "ERROR", "DEPLOY_ON_PUSH") })
	for _, want := range []string{"The update of shop on App Platform failed", "Branch main", "by Ana", "(01234567)", "apps/a-1"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	if strings.Contains(got, "more") {
		t.Error("only the first line of a commit message")
	}
	if a, err := c.p.newsAlerts(t.Context()); err != nil || len(a) != 1 {
		t.Error("the overview should show it", a, err)
	}
	got = poll(func() {
		app["last_deployment_created_at"] = "later"
		deploys = append([]any{dep("d-5", "ACTIVE", "MAINTENANCE"), dep("d-4", "SUPERSEDED", "DEPLOY_ON_PUSH")}, deploys...)
	})
	if strings.Count(got, "\n") != 0 {
		t.Errorf("neither is an update: %s", got)
	}
	got = poll(func() {
		app["last_deployment_created_at"] = "even later"
		deploys = append([]any{dep("d-6", "ACTIVE", "DEPLOY_ON_PUSH")}, deploys...)
	})
	if strings.Count(got, "shop was updated on App Platform") != 1 || strings.Count(got, "\n") != 1 {
		t.Errorf("one message for a deploy: %s", got)
	}
	if a, _ := c.p.newsAlerts(t.Context()); len(a) != 0 {
		t.Error("it's fine now", a)
	}
	if err := c.p.sendNews(t.Context()); err != nil {
		t.Fatal(err)
	}
	var left int
	if _ = c.p.db.QueryRow("SELECT count(*) FROM news WHERE told=0").Scan(&left); left != 0 {
		t.Error("nobody to tell, so it's done")
	}
}

func TestAppsUpdatedOnServers(t *testing.T) {
	c := newPanel(t, nil).setup()
	if _, err := c.p.db.Exec("INSERT INTO servers(id,name,created_at) VALUES('srv_a','web-1',1)"); err != nil {
		t.Fatal(err)
	}
	tell := func(u wire.AppUpdate) {
		t.Helper()
		if err := c.p.appUpdated(t.Context(), "srv_a", u); err != nil {
			t.Fatal(err)
		}
	}
	tell(wire.AppUpdate{Apps: []string{"shop"}, Dir: "/var/www/shop", State: wire.UpdateRuns, Branch: "main", Commit: "0123456789abcdef", Message: "Fix\r\nBcc: x", Author: "Ana"})
	tell(wire.AppUpdate{Apps: []string{"cms", "jobs"}, Dir: "/srv/cms", State: wire.UpdateCrashes})
	tell(wire.AppUpdate{Apps: []string{"cms"}, Dir: "/srv/cms", State: "made up"})
	got := c.news()
	for _, want := range []string{"shop was updated on web-1. Branch main “Fix” by Ana (01234567). It runs.", "cms, jobs were updated on web-1 and kept restarting. Its files in /srv/cms changed"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	if strings.Contains(got, "Bcc") || strings.Count(got, "\n") != 1 {
		t.Error(got)
	}
	for range 100 {
		tell(wire.AppUpdate{Apps: []string{"x"}, Dir: "/x", State: wire.UpdateRuns})
	}
	if n := strings.Count(c.news(), "\n"); n > 30 {
		t.Errorf("a server that somebody took over sent %d messages", n)
	}
}

func TestOthersTextIsNoMarkdown(t *testing.T) {
	if got := noMarkdown.Replace("[ok](https://evil.test) **now** `x`"); strings.Contains(got, "[ok](") && !strings.Contains(got, `\[ok\](`) || strings.Contains(got, " **") {
		t.Error(got)
	}
}
