package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// doClient talks to DigitalOcean. Apart from reading and creating it can change
// a database's list of trusted sources and delete a droplet, and nothing else:
// there is no way to delete an app or a database cluster, even by mistake.
type doClient struct {
	base, token string
}

var (
	reFirewall = regexp.MustCompile(`^/v2/databases/[A-Za-z0-9-]+/firewall$`)
	reDroplet  = regexp.MustCompile(`^/v2/droplets/[0-9]+$`)
)

func (c doClient) do(ctx context.Context, method, path string, in, out any) error {
	if method != http.MethodGet && method != http.MethodPost && !(method == http.MethodPut && reFirewall.MatchString(path)) && !(method == http.MethodDelete && reDroplet.MatchString(path)) {
		return fmt.Errorf("the panel never sends %s to DigitalOcean", method)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return userErr(http.StatusBadGateway, "DigitalOcean couldn't be reached.")
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var e struct{ Message string }
		_ = json.Unmarshal(b, &e)
		if e.Message == "" {
			e.Message = res.Status
		}
		return userErr(http.StatusBadGateway, "DigitalOcean says: "+e.Message)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// all reads every page of a list.
func all[T any](ctx context.Context, c doClient, path, key string) ([]T, error) {
	out := []T{}
	for page := 1; page <= 50; page++ {
		var body map[string]json.RawMessage
		if err := c.do(ctx, "GET", fmt.Sprintf("%s?page=%d&per_page=100", path, page), nil, &body); err != nil {
			return nil, err
		}
		var l []T
		if len(body[key]) > 0 {
			if err := json.Unmarshal(body[key], &l); err != nil {
				return nil, err
			}
		}
		out = append(out, l...)
		if len(l) < 100 {
			break
		}
	}
	return out, nil
}

// Only the fields below are kept. In particular the connection passwords that
// DigitalOcean returns with database clusters are never stored or passed on.

type Droplet struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Memory int    `json:"memory"`
	VCPUs  int    `json:"vcpus"`
	Disk   int    `json:"disk"`
	Region struct {
		Slug string `json:"slug"`
	} `json:"region"`
	Size struct {
		Monthly float64 `json:"price_monthly"`
	} `json:"size"`
	VPC      string `json:"vpc_uuid"`
	Networks struct {
		V4 []struct {
			IP   string `json:"ip_address"`
			Type string `json:"type"`
		} `json:"v4"`
	} `json:"networks"`
}

type DODeployment struct {
	ID      string    `json:"id"`
	Cause   string    `json:"cause"`
	Phase   string    `json:"phase"`
	Created time.Time `json:"created_at"`
	Updated time.Time `json:"updated_at"`
	Details struct {
		Type string `json:"type"`
		Push struct {
			GitHub    doSource `json:"github"`
			GitLab    doSource `json:"gitlab"`
			Bitbucket doSource `json:"bitbucket"`
			Username  string   `json:"username"`
			Author    string   `json:"commit_author"`
			SHA       string   `json:"commit_sha"`
			Message   string   `json:"commit_message"`
		} `json:"git_push"`
		User struct {
			Name string `json:"name"`
		} `json:"digitalocean_user_action"`
	} `json:"cause_details"`
}

type doSource struct {
	Branch string `json:"branch"`
}

type doComponent struct {
	Name  string `json:"name"`
	Size  string `json:"instance_size_slug"`
	Count int    `json:"instance_count"`
}

// doHealth is how one component of a running app is doing.
type doHealth struct {
	Name    string  `json:"name"`
	CPU     float64 `json:"cpu_usage_percent"`
	Memory  float64 `json:"memory_usage_percent"`
	Desired int     `json:"replicas_desired"`
	Ready   int     `json:"replicas_ready"`
	State   string  `json:"state"`
}

type DOApp struct {
	ID   string `json:"id"`
	Spec struct {
		Name    string `json:"name"`
		Domains []struct {
			Domain string `json:"domain"`
		} `json:"domains"`
		Services  []doComponent `json:"services,omitempty"`
		Workers   []doComponent `json:"workers,omitempty"`
		Jobs      []doComponent `json:"jobs,omitempty"`
		Databases []struct {
			Name    string `json:"name"`
			Cluster string `json:"cluster_name"`
			Engine  string `json:"engine"`
		} `json:"databases,omitempty"`
	} `json:"spec"`
	LiveURL string `json:"live_url"`
	Region  struct {
		Slug string `json:"slug"`
	} `json:"region"`
	Active     *DODeployment `json:"active_deployment"`
	InProgress *DODeployment `json:"in_progress_deployment"`
	Pending    *DODeployment `json:"pending_deployment"`
	Pinned     *DODeployment `json:"pinned_deployment"`
	LastDeploy string        `json:"last_deployment_created_at"`
	Updated    time.Time     `json:"updated_at"`
	Health     []doHealth    `json:"health"`
}

type DODatabase struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
	Status  string `json:"status"`
	Region  string `json:"region"`
	Size    string `json:"size"`
	Nodes   int    `json:"num_nodes"`
	Network string `json:"private_network_uuid"`
}

type doData struct {
	Connected bool         `json:"connected"`
	At        int64        `json:"at"`
	Error     string       `json:"error"`
	Droplets  []Droplet    `json:"droplets"`
	Apps      []DOApp      `json:"apps"`
	Databases []DODatabase `json:"databases"`
}

// doSync holds the last answer, so pages open without waiting on DigitalOcean.
type doSync struct {
	mu   sync.Mutex
	data doData
	run  sync.Mutex

	health   map[string][]doHealth
	healthAt time.Time
	marks    map[string]string // what watchDeploys saw last
}

func (p *Panel) doClient(ctx context.Context) (doClient, error) {
	tok, err := p.secret(ctx, "do_token")
	if err != nil {
		return doClient{}, err
	}
	if tok == "" {
		return doClient{}, userErr(http.StatusConflict, "Connect DigitalOcean in Settings first.")
	}
	return doClient{p.cfg.DOBase, tok}, nil
}

func (p *Panel) doState() doData {
	p.do.mu.Lock()
	defer p.do.mu.Unlock()
	return p.do.data
}

func (p *Panel) dropletOf(s *Server) *Droplet {
	d := p.doState()
	for i := range d.Droplets {
		if s.DropletID != 0 && d.Droplets[i].ID == s.DropletID {
			return &d.Droplets[i]
		}
		if s.DropletID != 0 || s.IP == "" {
			continue
		}
		for _, n := range d.Droplets[i].Networks.V4 {
			if n.IP == s.IP {
				return &d.Droplets[i]
			}
		}
	}
	return nil
}

func (p *Panel) refreshDO(ctx context.Context) error {
	p.do.run.Lock()
	defer p.do.run.Unlock()
	tok, err := p.secret(ctx, "do_token")
	if err != nil {
		return err
	}
	next := doData{Droplets: []Droplet{}, Apps: []DOApp{}, Databases: []DODatabase{}}
	if tok != "" {
		c := doClient{p.cfg.DOBase, tok}
		next.Connected, next.At = true, now()
		var e1, e2, e3 error
		var wg sync.WaitGroup
		wg.Go(func() { next.Droplets, e1 = all[Droplet](ctx, c, "/v2/droplets", "droplets") })
		wg.Go(func() { next.Apps, e2 = all[DOApp](ctx, c, "/v2/apps", "apps") })
		wg.Go(func() { next.Databases, e3 = all[DODatabase](ctx, c, "/v2/databases", "databases") })
		wg.Wait()
		// Keep showing the last good list of whatever failed, and say so.
		old := p.doState()
		if e1 != nil {
			next.Droplets = append([]Droplet{}, old.Droplets...)
		}
		if e2 != nil {
			next.Apps = append([]DOApp{}, old.Apps...)
		}
		if e3 != nil {
			next.Databases = append([]DODatabase{}, old.Databases...)
		}
		p.appHealth(ctx, c, next.Apps)
		if e2 == nil {
			if err := p.watchDeploys(ctx, c, next.Apps); err != nil {
				p.Log.Warn("couldn't look at the deploys on App Platform", "err", err)
			}
		}
		if err := errors.Join(e1, e2, e3); err != nil {
			next.Error, _, _ = strings.Cut(err.Error(), "\n")
		}
	}
	p.do.mu.Lock()
	p.do.data = next
	p.do.mu.Unlock()
	p.bus.publish("do", next.At)
	return nil
}

// appHealth adds how each app is doing. That takes a request per app, so it is
// asked for every five minutes only. An app without an answer shows none.
func (p *Panel) appHealth(ctx context.Context, c doClient, apps []DOApp) {
	if time.Since(p.do.healthAt) > 5*time.Minute || p.do.health == nil {
		got := make([][]doHealth, len(apps))
		slots := make(chan struct{}, 5)
		var wg sync.WaitGroup
		for i := range apps {
			if apps[i].Active == nil {
				continue
			}
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				got[i], _ = readHealth(ctx, c, apps[i].ID)
			})
		}
		wg.Wait()
		p.do.health, p.do.healthAt = map[string][]doHealth{}, time.Now()
		for i := range apps {
			p.do.health[apps[i].ID] = got[i]
		}
	}
	for i := range apps {
		apps[i].Health = append([]doHealth{}, p.do.health[apps[i].ID]...)
	}
}

func readHealth(ctx context.Context, c doClient, id string) ([]doHealth, error) {
	var h struct {
		App struct{ Components []doHealth } `json:"app_health"`
	}
	err := c.do(ctx, "GET", "/v2/apps/"+id+"/health", nil, &h)
	return append([]doHealth{}, h.App.Components...), err
}

func (p *Panel) handleDO(w http.ResponseWriter, r *http.Request, s *session) error {
	return reply(w, p.doFor(r.Context()))
}

func (p *Panel) handleDOToken(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Token, Code string }](r)
	if err != nil {
		return err
	}
	if s.Role != "owner" {
		return userErr(http.StatusForbidden, "Only the owner can change this.")
	}
	in.Token = strings.TrimSpace(in.Token)
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	if in.Token != "" {
		if err := (doClient{p.cfg.DOBase, in.Token}).do(r.Context(), "GET", "/v2/apps?per_page=1", nil, nil); err != nil {
			return err
		}
	}
	if err := p.setSecret(r.Context(), "do_token", in.Token); err != nil {
		return err
	}
	what := "connected"
	if in.Token == "" {
		what = "disconnected"
	}
	p.log(r, s, "digitalocean.token", "DigitalOcean", what)
	if err := p.refreshDO(r.Context()); err != nil {
		return err
	}
	return reply(w, p.doState())
}

var reUUID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

func (p *Panel) handleDOApp(w http.ResponseWriter, r *http.Request, s *session) error {
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	id := r.PathValue("doid")
	if !reUUID.MatchString(id) {
		return errNotFound
	}
	var app struct{ App DOApp }
	if err := c.do(r.Context(), "GET", "/v2/apps/"+id, nil, &app); err != nil {
		return err
	}
	var deps struct{ Deployments []DODeployment }
	if err := c.do(r.Context(), "GET", "/v2/apps/"+id+"/deployments?per_page=20", nil, &deps); err != nil {
		return err
	}
	if app.App.Active != nil {
		app.App.Health, _ = readHealth(r.Context(), c, id) // the page works without it
	}
	return reply(w, map[string]any{"app": app.App, "deployments": append([]DODeployment{}, deps.Deployments...)})
}

func (p *Panel) handleDOAction(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Deployment string }](r)
	if err != nil {
		return err
	}
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	id, act := r.PathValue("doid"), r.PathValue("act")
	if !reUUID.MatchString(id) || in.Deployment != "" && !reUUID.MatchString(in.Deployment) {
		return errNotFound
	}
	base := "/v2/apps/" + id
	switch act {
	case "deploy":
		err = c.do(r.Context(), "POST", base+"/deployments", map[string]bool{"force_build": false}, nil)
	case "restart":
		err = c.do(r.Context(), "POST", base+"/restart", map[string]any{}, nil)
	case "cancel":
		err = c.do(r.Context(), "POST", base+"/deployments/"+in.Deployment+"/cancel", map[string]any{}, nil)
	case "rollback":
		body := map[string]any{"deployment_id": in.Deployment, "skip_pin": false}
		var v struct {
			Valid bool
			Error struct{ Message string }
		}
		if err = c.do(r.Context(), "POST", base+"/rollback/validate", body, &v); err == nil {
			if !v.Valid {
				return userErr(http.StatusConflict, "DigitalOcean won't roll back to that deployment: "+v.Error.Message)
			}
			err = c.do(r.Context(), "POST", base+"/rollback", body, nil)
		}
	case "commit", "revert": // keep a rollback, or go back to the newest deployment
		err = c.do(r.Context(), "POST", base+"/rollback/"+act, map[string]any{}, nil)
	default:
		return errNotFound
	}
	if err != nil {
		return err
	}
	name := id
	for _, a := range p.doState().Apps {
		if a.ID == id {
			name = a.Spec.Name
		}
	}
	p.log(r, s, "appplatform."+act, name, in.Deployment)
	go func() { _ = p.refreshDO(p.ctx) }()
	return reply(w, nil)
}

const maxLog = 1 << 20

// handleDOLogs returns the end of a build, deploy or run log.
func (p *Panel) handleDOLogs(w http.ResponseWriter, r *http.Request, s *session) error {
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	id, q := r.PathValue("doid"), r.URL.Query()
	kind, dep := q.Get("type"), q.Get("deployment")
	if !reUUID.MatchString(id) || !reUUID.MatchString(dep) || kind != "BUILD" && kind != "DEPLOY" && kind != "RUN" {
		return errNotFound
	}
	var l struct {
		Live     string   `json:"live_url"`
		Historic []string `json:"historic_urls"`
	}
	if err := c.do(r.Context(), "GET", "/v2/apps/"+id+"/deployments/"+dep+"/logs?type="+kind+"&follow=false", nil, &l); err != nil {
		return err
	}
	text := ""
	for _, u := range l.Historic {
		t, err := fetchLog(r.Context(), u)
		if err != nil {
			return err
		}
		text += t
	}
	if len(l.Historic) == 0 && l.Live != "" {
		if text, err = fetchLog(r.Context(), l.Live); err != nil {
			return err
		}
	}
	if len(text) > maxLog {
		text = "(earlier lines left out)\n" + text[len(text)-maxLog:]
	}
	return reply(w, map[string]string{"text": strings.ToValidUTF8(text, "")})
}

// fetchLog reads a log address handed out by DigitalOcean. Those are
// pre-signed, so our token must not go along.
func fetchLog(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch u.Scheme {
	case "https":
		req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
		if err != nil {
			return "", err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", userErr(http.StatusBadGateway, "The log couldn't be downloaded from DigitalOcean.")
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return "", userErr(http.StatusBadGateway, "The log couldn't be downloaded from DigitalOcean: "+res.Status)
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20)) // a live log ends with our timeout
		return string(b), nil
	case "wss":
		ws, _, err := websocket.Dial(ctx, raw, nil)
		if err != nil {
			return "", userErr(http.StatusBadGateway, "The live log couldn't be opened.")
		}
		defer ws.CloseNow()
		ws.SetReadLimit(4 << 20)
		// Take what is there now; the page asks again to get more.
		rc, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		var out strings.Builder
		for out.Len() < 4*maxLog {
			_, b, err := ws.Read(rc)
			if err != nil {
				break
			}
			var m struct{ Data string }
			if json.Unmarshal(b, &m) == nil && m.Data != "" {
				out.WriteString(m.Data)
			} else {
				out.Write(b)
			}
		}
		return out.String(), nil
	}
	return "", errors.New("unexpected log address")
}
