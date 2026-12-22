package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// dialDO opens a live address handed out by DigitalOcean. Those carry their
// own short-lived token, so ours must not go along.
func (p *Panel) dialDO(ctx context.Context, raw string) (*websocket.Conn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	if u.Scheme != "wss" && !(u.Scheme == "ws" && p.cfg.PrivateIPs) {
		return nil, userErr(http.StatusBadGateway, "DigitalOcean sent an address the panel doesn't trust.")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, u.String(), nil)
	if err != nil {
		p.Log.Warn("digitalocean live connection failed", "host", u.Host) // the error would show the token
		return nil, userErr(http.StatusBadGateway, "DigitalOcean's live connection couldn't be opened.")
	}
	ws.SetReadLimit(4 << 20)
	return ws, nil
}

// liveText is one message of a live log or a console.
func liveText(b []byte) string {
	var m struct{ Data *string }
	if json.Unmarshal(b, &m) == nil && m.Data != nil {
		return *m.Data
	}
	return string(b)
}

// handleDOFollow streams a log while it is being written.
func (p *Panel) handleDOFollow(w http.ResponseWriter, r *http.Request, s *session) error {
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
		Live string `json:"live_url"`
	}
	if err := c.do(r.Context(), "GET", "/v2/apps/"+id+"/deployments/"+dep+"/logs?type="+kind+"&follow=true&tail_lines=300", nil, &l); err != nil {
		return err
	}
	st := newSSE(w)
	st.send("ready", true)
	if l.Live == "" {
		st.send("end", "Finished. There is nothing live to follow.")
		return nil
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ws, err := p.dialDO(ctx, l.Live)
	if err != nil {
		st.send("end", err.Error())
		return nil
	}
	defer ws.CloseNow()
	text := make(chan string)
	go func() {
		defer close(text)
		for {
			_, b, err := ws.Read(ctx)
			if err != nil {
				return
			}
			select {
			case text <- liveText(b):
			case <-ctx.Done():
				return
			}
		}
	}()
	// Sign-out has to end this too.
	check := time.NewTicker(time.Minute)
	defer check.Stop()
	rest := ""
	for {
		select {
		case <-check.C:
			if s, err := p.session(r); err != nil || s == nil {
				return nil
			}
			st.sendRaw("ping", json.RawMessage("true"))
		case t, ok := <-text:
			if !ok {
				if rest != "" {
					st.send("line", map[string]string{"line": rest})
				}
				st.send("end", "Finished")
				return nil
			}
			rest += t
			for {
				line, after, ok := strings.Cut(rest, "\n")
				if !ok {
					break
				}
				st.send("line", map[string]string{"line": strings.TrimRight(line, "\r")})
				rest = after
			}
			if len(rest) > 64<<10 {
				st.send("line", map[string]string{"line": rest})
				rest = ""
			}
		case <-ctx.Done():
			return nil
		}
	}
}

const consoleIdle = 20 * time.Minute

// handleDOConsole passes a shell inside an App Platform component to the
// browser. It can do anything the app can, so it needs a fresh 2FA code.
func (p *Panel) handleDOConsole(w http.ResponseWriter, r *http.Request, s *session) error {
	if !s.canDestroy() {
		return userErr(http.StatusForbidden, "Only owners and admins can open a console.")
	}
	if s.elevated < now() {
		return userErr(http.StatusForbidden, "Enter a 2FA code first.")
	}
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	id, component := r.PathValue("doid"), r.URL.Query().Get("component")
	if !reUUID.MatchString(id) || !reUUID.MatchString(component) {
		return errNotFound
	}
	// Accept refuses other origins, which is what keeps other sites out here.
	near, err := websocket.Accept(w, r, nil)
	if err != nil {
		return nil // it has answered already
	}
	defer near.CloseNow()
	near.SetReadLimit(256 << 10)
	var got struct{ URL string }
	var far *websocket.Conn
	if err = c.do(r.Context(), "GET", "/v2/apps/"+id+"/components/"+component+"/exec", nil, &got); err == nil {
		far, err = p.dialDO(r.Context(), got.URL)
	}
	if err != nil {
		_ = near.Close(websocket.StatusInternalError, cut(err.Error(), 100)) // the only text a browser gets to see
		return nil
	}
	defer far.CloseNow()
	name := p.platformName(id) + " / " + component
	p.log(r, s, "appplatform.console", name, "opened")
	start := time.Now()
	defer func() {
		p.audit(context.Background(), s.Name, clientIP(r), "appplatform.console", name, fmt.Sprintf("closed after %d min", int(time.Since(start).Minutes())))
	}()

	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	typed := make(chan []byte)
	go func() { // from DigitalOcean to the browser
		defer cancel()
		for {
			_, b, err := far.Read(ctx)
			if err != nil {
				return
			}
			if near.Write(ctx, websocket.MessageText, []byte(strings.ToValidUTF8(liveText(b), "?"))) != nil {
				return
			}
		}
	}()
	go func() { // and back; only the two things a terminal does
		defer cancel()
		for {
			var in struct {
				Op     string `json:"op"`
				Data   string `json:"data,omitempty"`
				Width  int    `json:"width,omitempty"`
				Height int    `json:"height,omitempty"`
			}
			_, b, err := near.Read(ctx)
			if err != nil || json.Unmarshal(b, &in) != nil {
				return
			}
			switch {
			case in.Op == "stdin":
				in.Width, in.Height = 0, 0
			case in.Op == "resize" && in.Width > 0 && in.Width < 1000 && in.Height > 0 && in.Height < 1000:
				in.Data = ""
			default:
				continue
			}
			b, _ = json.Marshal(in)
			select {
			case typed <- b:
			case <-ctx.Done():
				return
			}
		}
	}()
	beat := time.NewTicker(30 * time.Second)
	defer beat.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			_ = near.Close(websocket.StatusNormalClosure, "The console was closed")
			return nil
		case b := <-typed:
			last = time.Now()
			if far.Write(ctx, websocket.MessageText, b) != nil {
				return nil
			}
		case <-beat.C:
			if s, err := p.session(r); err != nil || s == nil || time.Since(last) > consoleIdle {
				_ = near.Close(websocket.StatusPolicyViolation, "Closed after 20 minutes without typing, or because you signed out")
				return nil
			}
			if far.Write(ctx, websocket.MessageText, []byte(`{"op":"stdin","data":""}`)) != nil {
				return nil
			}
		}
	}
}

func (p *Panel) platformName(id string) string {
	for _, a := range p.doState().Apps {
		if a.ID == id {
			return a.Spec.Name
		}
	}
	return id
}

type clusterBackup struct {
	Created time.Time `json:"created_at"`
	GB      float64   `json:"size_gigabytes"`
}

// handleDOCluster shows a cluster's own daily backups. They are made and kept
// by DigitalOcean, and restored there into a new cluster.
func (p *Panel) handleDOCluster(w http.ResponseWriter, r *http.Request, s *session) error {
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	id := r.PathValue("doid")
	if !reUUID.MatchString(id) {
		return errNotFound
	}
	var got struct{ Backups []clusterBackup }
	if err := c.do(r.Context(), "GET", "/v2/databases/"+id+"/backups", nil, &got); err != nil {
		return err
	}
	return reply(w, map[string]any{"backups": append([]clusterBackup{}, got.Backups...)})
}
