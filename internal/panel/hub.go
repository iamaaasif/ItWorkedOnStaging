package panel

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/coder/websocket"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/agent"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const tokenLife = 30 * time.Minute

// link is one connected server.
type link struct {
	peer    *wire.Peer
	since   time.Time
	metrics *wire.Metrics
	events  int // of this minute
	minute  time.Time
}

type hub struct {
	mu      sync.Mutex
	links   map[string]*link
	history sync.Map // server id -> *series
}

// series keeps one sample a minute for the last six hours.
type series struct {
	mu   sync.Mutex
	list []wire.Metrics
}

func (s *series) add(m wire.Metrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.list); n > 0 && m.At.Sub(s.list[n-1].At) < time.Minute {
		return
	}
	s.list = append(s.list, m)
	if len(s.list) > 360 {
		s.list = append([]wire.Metrics(nil), s.list[len(s.list)-360:]...)
	}
}

func (s *series) all() []wire.Metrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wire.Metrics{}, s.list...)
}

func (h *hub) series(id string) *series {
	v, _ := h.history.LoadOrStore(id, &series{})
	return v.(*series)
}

func (h *hub) get(id string) (link, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.links[id]
	if l == nil {
		return link{}, false
	}
	return *l, true
}

// agentError is a refusal or failure reported by a server.
type agentError struct{ err error }

func (e *agentError) Error() string { return e.err.Error() }
func (e *agentError) Unwrap() error { return e.err }

// call runs one typed operation on a server.
func (p *Panel) call(ctx context.Context, server, op string, in, out any, chunk func(json.RawMessage)) error {
	l, ok := p.hub.get(server)
	if !ok {
		return userErr(http.StatusConflict, "The server is offline, so this can't run now. Its apps keep running.")
	}
	err := l.peer.Call(ctx, op, in, out, chunk)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if errors.Is(err, wire.ErrClosed) {
		return userErr(http.StatusBadGateway, "The connection to the server was lost in the middle of this. Its apps keep running. Try again once it is back online.")
	}
	return &agentError{err}
}

func (p *Panel) quick(ctx context.Context, server, op string, in, out any) error {
	return p.within(ctx, 30*time.Second, server, op, in, out)
}

func (p *Panel) within(ctx context.Context, limit time.Duration, server, op string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := p.call(ctx, server, op, in, out, nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return userErr(http.StatusGatewayTimeout, "The server took too long to answer.")
	}
	return err
}

// AgentTLS is the setup of the port agents dial. A client certificate is
// optional here because enrolling happens before a server has one.
func (p *Panel) AgentTLS() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.ca.Server},
		ClientCAs: p.ca.Pool(), ClientAuth: tls.VerifyClientCertIfGiven, NextProtos: []string{"http/1.1"}}
}

// AgentHandler serves only agents and the installer, never the dashboard.
func (p *Panel) AgentHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /install.sh", p.agentInstaller)
	mux.HandleFunc("GET /agent/{arch}", p.agentBinary)
	mux.HandleFunc("POST /enroll", p.agentEnroll)
	mux.HandleFunc("POST /renew", p.agentRenew)
	mux.HandleFunc("GET /link", p.agentLink)
	return mux
}

//go:embed install.sh
var installSh string
var installTmpl = template.Must(template.New("install").Parse(installSh))

func (p *Panel) agentAddr() string { return net.JoinHostPort(p.cfg.AgentHost, p.cfg.AgentPort) }

func (p *Panel) agentInstaller(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript")
	_ = installTmpl.Execute(w, map[string]string{"Panel": p.agentAddr(), "Pin": p.ca.Pin})
}

func (p *Panel) agentBinary(w http.ResponseWriter, r *http.Request) {
	arch := r.PathValue("arch")
	if arch != "amd64" && arch != "arm64" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, filepath.Join(p.cfg.AgentDir, "iwos-agent-linux-"+arch))
}

func (p *Panel) installCommand(token string) string {
	return fmt.Sprintf("curl -fsSk --pinnedpubkey 'sha256//%s' https://%s/install.sh | sudo bash -s -- %s", p.ca.Pin, p.agentAddr(), token)
}

func (p *Panel) newToken(ctx context.Context, server string) (string, error) {
	tok := base64.RawURLEncoding.EncodeToString(random(24))
	tok = "t" + tok // never starts with a dash
	h := sha256.Sum256([]byte(tok))
	_, err := p.db.ExecContext(ctx, "UPDATE servers SET token_hash=?, token_expires=? WHERE id=?", h[:], time.Now().Add(tokenLife).Unix(), server)
	return tok, err
}

func remoteIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func (p *Panel) agentEnroll(w http.ResponseWriter, r *http.Request) {
	key := "enroll:" + remoteIP(r)
	if p.tries.wait(key) > 0 {
		http.Error(w, "too many tries, wait a little", http.StatusTooManyRequests)
		return
	}
	in, err := decode[agent.EnrollRequest](r)
	if err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	h := sha256.Sum256([]byte(in.Token))
	var id, name string
	err = p.db.QueryRowContext(r.Context(), "SELECT id,name FROM servers WHERE token_hash=? AND token_expires>?", h[:], now()).Scan(&id, &name)
	if errors.Is(err, sql.ErrNoRows) {
		p.tries.fail(key)
		http.Error(w, "this install command was already used or has expired; get a new one from the panel", http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "panel error", 500)
		return
	}
	cert, serial, err := p.ca.SignAgent([]byte(in.CSR), id)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	// The token is spent in the same statement that checks it, so two servers
	// can't both use it.
	res, err := p.db.ExecContext(r.Context(), "UPDATE servers SET token_hash=NULL, token_expires=0, cert_serial=?, cert_next='' WHERE id=? AND token_hash=?", serial, id, h[:])
	if err != nil {
		http.Error(w, "panel error", 500)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		http.Error(w, "this install command was already used", http.StatusForbidden)
		return
	}
	p.audit(r.Context(), "Agent", remoteIP(r), "server.enroll", name, "")
	_ = reply(w, agent.EnrollReply{CA: string(p.ca.CertPEM()), Cert: string(cert)})
}

// agentServer finds the server a client certificate belongs to. Certificates of
// removed or re-enrolled servers no longer match and are refused.
func (p *Panel) agentServer(r *http.Request) (id, name string, leaf *x509.Certificate, err error) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return "", "", nil, errors.New("client certificate needed")
	}
	leaf = r.TLS.VerifiedChains[0][0]
	serial := leaf.SerialNumber.Text(16)
	err = p.db.QueryRowContext(r.Context(), "SELECT id,name FROM servers WHERE id=? AND (cert_serial=? OR cert_next=?)", leaf.Subject.CommonName, serial, serial).Scan(&id, &name)
	return
}

func (p *Panel) agentRenew(w http.ResponseWriter, r *http.Request) {
	id, _, _, err := p.agentServer(r)
	if err != nil {
		http.Error(w, "unknown server", http.StatusForbidden)
		return
	}
	in, err := decode[agent.EnrollRequest](r)
	if err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	cert, serial, err := p.ca.SignAgent([]byte(in.CSR), id)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	// The old certificate stays valid until the new one is first used, in case
	// the answer gets lost.
	if _, err := p.db.ExecContext(r.Context(), "UPDATE servers SET cert_next=? WHERE id=?", serial, id); err != nil {
		http.Error(w, "panel error", 500)
		return
	}
	_ = reply(w, agent.EnrollReply{Cert: string(cert)})
}

func (p *Panel) agentLink(w http.ResponseWriter, r *http.Request) {
	id, name, leaf, err := p.agentServer(r)
	if err != nil {
		http.Error(w, "unknown server", http.StatusForbidden)
		return
	}
	if _, err := p.db.ExecContext(r.Context(), "UPDATE servers SET cert_serial=cert_next, cert_next='' WHERE id=? AND cert_next=?", id, leaf.SerialNumber.Text(16)); err != nil {
		http.Error(w, "panel error", 500)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	l := &link{since: time.Now()}
	l.peer = wire.NewPeer(ws, nil, func(op string, body json.RawMessage) { p.agentEvent(id, l, op, body) })
	p.hub.mu.Lock()
	old := p.hub.links[id]
	p.hub.links[id] = l
	p.hub.mu.Unlock()
	if old != nil {
		old.peer.Close()
	}
	_, _ = p.db.Exec("UPDATE servers SET ip=?, seen_at=? WHERE id=?", remoteIP(r), now(), id)
	p.Log.Info("server online", "server", name, "ip", remoteIP(r))

	err = l.peer.Run(p.ctx)

	p.hub.mu.Lock()
	mine := p.hub.links[id] == l
	if mine {
		delete(p.hub.links, id)
	}
	p.hub.mu.Unlock()
	if mine && p.ctx.Err() == nil {
		_, _ = p.db.Exec("UPDATE servers SET seen_at=? WHERE id=?", now(), id)
		p.bus.publish("server", map[string]any{"id": id, "online": false})
		p.Log.Warn("server offline", "server", name, "err", err)
	}
}

// An agent sends about 12 events a minute, each of a few KB. A server that
// somebody took over could send as many as the panel can bear, and more.
const (
	maxEvents = 60
	maxEvent  = 256 << 10
)

func (p *Panel) agentEvent(id string, l *link, op string, body json.RawMessage) {
	if time.Since(l.minute) > time.Minute {
		l.minute, l.events = time.Now(), 0
	}
	if l.events++; l.events > maxEvents || len(body) > maxEvent {
		time.Sleep(time.Second) // slows down this link only
		return
	}
	switch op {
	case wire.EvHello:
		var h wire.Hello
		if json.Unmarshal(body, &h) != nil {
			return
		}
		b, _ := json.Marshal(h)
		_, _ = p.db.Exec("UPDATE servers SET hello=? WHERE id=?", string(b), id)
		p.bus.publish("server", map[string]any{"id": id, "online": true})
	case wire.EvMetrics:
		var m wire.Metrics
		if json.Unmarshal(body, &m) != nil {
			return
		}
		m.At = time.Now().UTC() // the server's own clock may be off
		p.hub.mu.Lock()
		l.metrics = &m
		p.hub.mu.Unlock()
		p.hub.series(id).add(m)
		p.usage.add(id, m)
		p.bus.publish("metrics", map[string]any{"id": id, "metrics": m})
	case wire.EvUpdate:
		var u wire.AppUpdate
		if json.Unmarshal(body, &u) != nil {
			return
		}
		if err := p.appUpdated(p.ctx, id, u); err != nil {
			p.Log.Error("couldn't note an updated app", "err", err)
		}
	}
}

// --- servers in the API

type Server struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Protected bool          `json:"protected"`
	Online    bool          `json:"online"`
	Enrolled  bool          `json:"enrolled"`
	IP        string        `json:"ip"`
	Hello     wire.Hello    `json:"hello"`
	Seen      int64         `json:"seen"`
	Created   int64         `json:"created"`
	Metrics   *wire.Metrics `json:"metrics"`
	Apps      int           `json:"apps"`
	Droplet   *Droplet      `json:"droplet"`
	DropletID int64         `json:"dropletId"`
	Destroyed int64         `json:"destroyed"`
	Tags      []string      `json:"tags"`
	Outdated  bool          `json:"outdated"` // the panel has another version of the agent
}

func (p *Panel) servers(ctx context.Context, id string) ([]Server, error) {
	list, err := rows(ctx, p.db, func(r *sql.Rows, s *Server) error {
		var hello, serial string
		if err := r.Scan(&s.ID, &s.Name, &s.Protected, &s.IP, &hello, &serial, &s.Seen, &s.Created, &s.DropletID, &s.Destroyed, &s.Apps); err != nil {
			return err
		}
		s.Enrolled = serial != ""
		return json.Unmarshal([]byte(hello), &s.Hello)
	}, `SELECT id,name,protected,ip,hello,cert_serial,seen_at,created_at,droplet_id,destroyed_at,
		(SELECT count(*) FROM apps WHERE server_id=servers.id AND deleted_at=0) FROM servers WHERE (?='' OR id=?) AND `+inServers(ctx, "id")+` ORDER BY name`, id, id)
	if err != nil {
		return nil, err
	}
	tags, err := p.tags(ctx, "server")
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].Tags = append([]string{}, tags[list[i].ID]...)
		if l, ok := p.hub.get(list[i].ID); ok {
			list[i].Online, list[i].Metrics = true, l.metrics
		}
		s := &list[i]
		if s.Destroyed == 0 {
			s.Droplet = p.dropletOf(s)
		}
		s.Outdated = s.Online && p.cfg.Version != "" && s.Hello.Version != p.cfg.Version
	}
	return list, nil
}

func (p *Panel) server(ctx context.Context, id string) (*Server, error) {
	if id == "" {
		return nil, errNotFound
	}
	l, err := p.servers(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errNotFound
	}
	return &l[0], nil
}

func (p *Panel) handleServers(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.servers(r.Context(), "")
	if err != nil {
		return err
	}
	return reply(w, l)
}

func (p *Panel) handleServer(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	apps, err := p.apps(r.Context(), "a.server_id=?", sv.ID)
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"server": sv, "apps": apps, "history": p.hub.series(sv.ID).all()})
}

func (p *Panel) handleServerAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Name string }](r)
	if err != nil {
		return err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 60 {
		return userErr(400, "Give the server a name of up to 60 characters.")
	}
	id := "srv_" + strings.ToLower(base32id(10))
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO servers(id,name,created_at) VALUES(?,?,?)", id, in.Name, now()); err != nil {
		return unique(err, "There is already a server with that name.")
	}
	tok, err := p.newToken(r.Context(), id)
	if err != nil {
		return err
	}
	p.log(r, s, "server.add", in.Name, "")
	return reply(w, map[string]string{"id": id, "command": p.installCommand(tok)})
}

func (p *Panel) handleServerToken(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	tok, err := p.newToken(r.Context(), sv.ID)
	if err != nil {
		return err
	}
	p.log(r, s, "server.token", sv.Name, "new install command")
	return reply(w, map[string]string{"id": sv.ID, "command": p.installCommand(tok)})
}

func (p *Panel) handleServices(w http.ResponseWriter, r *http.Request, s *session) error {
	var out []wire.Service
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpServices, nil, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleServiceAction(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.ServiceAction](r)
	if err != nil {
		return err
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), sv.ID, wire.OpServiceAction, in, nil); err != nil {
		return err
	}
	p.log(r, s, "service."+in.Action, sv.Name, in.Name)
	return reply(w, nil)
}

// handleServerProtect only turns protection on. Turning it off is a confirmed
// action.
func (p *Panel) handleServerProtect(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if _, err := p.db.ExecContext(r.Context(), "UPDATE servers SET protected=1 WHERE id=?", sv.ID); err != nil {
		return err
	}
	p.log(r, s, "server.protect", sv.Name, "")
	return reply(w, nil)
}
