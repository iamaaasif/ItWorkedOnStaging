package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

// userErr is an error whose text is meant for the person using the panel.
func userErr(code int, msg string) error { return &httpError{code, msg} }

var errNotFound = userErr(http.StatusNotFound, "That doesn't exist, or was removed.")

func reply(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	return json.NewEncoder(w).Encode(v)
}

func decode[T any](r *http.Request) (v T, err error) {
	d := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	if err = d.Decode(&v); err != nil {
		err = userErr(400, "The request couldn't be read.")
	}
	return
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, errNotFound
	}
	return id, nil
}

type ipKey struct{}

func clientIP(r *http.Request) string {
	ip, _ := r.Context().Value(ipKey{}).(string)
	return ip
}

// realIP believes proxy headers only from proxies we were told to trust.
func (p *Panel) realIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, _ := netip.ParseAddr(host)
	ip = ip.Unmap()
	if inAny(p.cfg.TrustProxy, ip) {
		if fwd, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); err == nil {
			return fwd.Unmap()
		}
	}
	return ip
}

func inAny(nets []netip.Prefix, ip netip.Addr) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (p *Panel) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	code, msg := http.StatusInternalServerError, "Something went wrong in the panel. The details are in its log."
	var he *httpError
	var ae *agentError
	switch {
	case errors.As(err, &he):
		code, msg = he.code, he.msg
	case errors.As(err, &ae):
		code, msg = http.StatusBadGateway, ae.Error()
	case errors.Is(err, syscall.ENOSPC) || strings.Contains(err.Error(), "database or disk is full"):
		code, msg = http.StatusInsufficientStorage, "The disk of the panel's own server is full, so nothing can be saved. Free some space there and try again."
		p.Log.Error("disk full", "path", r.URL.Path, "err", err)
	default:
		p.Log.Error("request failed", "path", r.URL.Path, "err", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

type handler func(http.ResponseWriter, *http.Request) error
type authed func(http.ResponseWriter, *http.Request, *session) error

// Handler is the whole web side: API and UI.
func (p *Panel) Handler(ui fs.FS) http.Handler {
	mux := http.NewServeMux()
	open := func(pat string, h handler) {
		mux.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
			if err := h(w, r); err != nil {
				p.fail(w, r, err)
			}
		})
	}
	// Everything registered with auth needs a signed-in user with the right
	// role; see routeRole.
	auth := func(pat string, h authed) {
		open(pat, func(w http.ResponseWriter, r *http.Request) error {
			s, err := p.session(r)
			if err != nil {
				return err
			}
			if s == nil {
				return userErr(http.StatusUnauthorized, "Sign in first.")
			}
			if err := s.atLeast(roleFor(pat)); err != nil {
				return err
			}
			if s.Limited {
				r = r.WithContext(withLimit(r.Context(), s.ID))
				if err := p.admit(r.Context(), pat, r); err != nil {
					return err
				}
			}
			return h(w, r, s)
		})
	}

	open("GET /healthz", func(w http.ResponseWriter, r *http.Request) error {
		return p.db.PingContext(r.Context())
	})
	open("GET /api/state", p.handleState)
	open("POST /api/setup/begin", p.handleSetupBegin)
	open("POST /api/setup", p.handleSetup)
	open("POST /api/login", p.handleLogin)
	open("POST /api/reset/begin", p.handleResetBegin)
	open("POST /api/reset", p.handleReset)
	open("POST /api/join/begin", p.handleJoinBegin)
	open("POST /api/join", p.handleJoin)
	auth("POST /api/logout", p.handleLogout)
	auth("POST /api/elevate", p.handleElevate)
	auth("GET /api/live", p.handleLive)
	auth("GET /api/overview", p.handleOverview)
	auth("GET /api/audit", p.handleAudit)

	auth("GET /api/team", p.handleTeam)
	auth("PUT /api/team/{id}", p.handleRole)
	auth("POST /api/team/invites", p.handleInvite)
	auth("DELETE /api/team/invites/{id}", p.handleInviteRemove)
	auth("POST /api/team/addresses", p.handleAddressAdd)
	auth("DELETE /api/team/addresses", p.handleAddressRemove)

	auth("GET /api/servers", p.handleServers)
	auth("POST /api/servers", p.handleServerAdd)
	auth("GET /api/servers/{sid}", p.handleServer)
	auth("POST /api/servers/{sid}/token", p.handleServerToken)
	auth("GET /api/servers/{sid}/services", p.handleServices)
	auth("POST /api/servers/{sid}/services", p.handleServiceAction)
	auth("POST /api/servers/{sid}/protect", p.handleServerProtect)
	auth("GET /api/servers/{sid}/stack", p.handleStack)
	auth("POST /api/servers/{sid}/stack", p.handleStackInstall)
	auth("GET /api/servers/{sid}/security", p.handleSecurity)
	auth("PUT /api/servers/{sid}/security", p.handleSecuritySave)
	auth("GET /api/servers/{sid}/guard", p.handleGuard)
	auth("PUT /api/servers/{sid}/guard", p.handleGuardSave)
	auth("POST /api/servers/{sid}/guard/ban", p.handleGuardBan)
	auth("GET /api/servers/{sid}/survey", p.handleSurvey)
	auth("POST /api/servers/{sid}/watch", p.handleWatch)
	auth("GET /api/servers/{sid}/cyberpanel", p.handleCyber)
	auth("POST /api/servers/{sid}/cyberpanel", p.handleCyberConnect)
	auth("DELETE /api/servers/{sid}/cyberpanel", p.handleCyberDisconnect)
	auth("GET /api/servers/{sid}/cyberpanel/sites", p.handleCyberSites)
	auth("POST /api/servers/{sid}/cyberpanel/sites", p.handleCyberSiteAdd)
	auth("POST /api/servers/{sid}/cyberpanel/ssl", p.handleCyberSSL)
	auth("GET /api/servers/{sid}/cyberpanel/boxes", p.handleCyberBoxes)
	auth("POST /api/servers/{sid}/cyberpanel/boxes", p.handleCyberBox)
	auth("PUT /api/servers/{sid}/cyberpanel/boxes", p.handleCyberBox)
	auth("GET /api/servers/{sid}/running", p.handleRuns)
	auth("GET /api/servers/{sid}/running/logs", p.handleRunLogs)
	auth("GET /api/servers/{sid}/running/logs/zip", p.handleRunLogZip)
	auth("POST /api/servers/{sid}/running/action", p.handleRunAction)
	auth("POST /api/servers/{sid}/running/update", p.handleRunUpdate)
	auth("PUT /api/servers/{sid}/running", p.handleRunSave)
	auth("GET /api/docker", p.handleDockerAll)
	auth("GET /api/servers/{sid}/docker", p.handleDocker)
	auth("POST /api/servers/{sid}/docker", p.handleDockerAdd)
	auth("POST /api/servers/{sid}/docker-install", p.handleDockerInstall)
	auth("POST /api/servers/{sid}/docker-login", p.handleDockerLogin)
	auth("GET /api/servers/{sid}/docker-images", p.handleDockerImages)
	auth("GET /api/servers/{sid}/docker/{project}", p.handleDockerApp)
	auth("PUT /api/servers/{sid}/docker/{project}", p.handleDockerSave)
	auth("POST /api/servers/{sid}/docker/{project}/action", p.handleDockerAction)
	auth("POST /api/servers/{sid}/docker/{project}/deploy", p.handleDockerDeploy)
	auth("GET /api/servers/{sid}/docker/{project}/logs", p.handleDockerLogs)
	auth("GET /api/servers/{sid}/docker/{project}/env", p.handleDockerEnv)
	auth("PUT /api/servers/{sid}/docker/{project}/env", p.handleDockerEnvSave)
	auth("GET /api/servers/{sid}/docker/{project}/env/reveal", p.handleDockerEnvReveal)
	auth("GET /api/servers/{sid}/db", p.handleDockerDBs)
	auth("GET /api/servers/{sid}/db/tables", p.handleDockerDBTables)
	auth("GET /api/servers/{sid}/db/rows", p.handleDockerDBRows)
	auth("GET /api/servers/{sid}/db/slow", p.handleDockerDBSlow)
	auth("POST /api/servers/{sid}/db/query", p.handleDockerDBQuery)
	auth("PUT /api/servers/{sid}/db/login", p.handleDBLogin)
	auth("DELETE /api/servers/{sid}/db/login", p.handleDBLoginForget)
	auth("POST /api/servers/{sid}/db/own", p.handleOwnDB)
	auth("POST /api/servers/{sid}/db/restore", p.handleOwnRestore)
	auth("POST /api/servers/{sid}/docker/{project}/db/own", p.handleOwnDB)
	auth("POST /api/servers/{sid}/docker/{project}/db/restore", p.handleOwnRestore)
	auth("GET /api/servers/{sid}/docker/{project}/db", p.handleDockerDBs)
	auth("GET /api/servers/{sid}/docker/{project}/db/tables", p.handleDockerDBTables)
	auth("GET /api/servers/{sid}/docker/{project}/db/rows", p.handleDockerDBRows)
	auth("GET /api/servers/{sid}/docker/{project}/db/slow", p.handleDockerDBSlow)
	auth("POST /api/servers/{sid}/docker/{project}/db/query", p.handleDockerDBQuery)
	auth("PUT /api/servers/{sid}/docker/{project}/db/login", p.handleDBLogin)
	auth("DELETE /api/servers/{sid}/docker/{project}/db/login", p.handleDBLoginForget)
	auth("GET /api/servers/{sid}/docker/{project}/file", p.handleDockerFile)
	auth("PUT /api/servers/{sid}/docker/{project}/file", p.handleDockerFileSave)
	auth("POST /api/servers/{sid}/update", p.handleAgentUpdate)
	auth("GET /api/servers/{sid}/files", p.handlePlaces)
	auth("GET /api/servers/{sid}/files/read", p.handlePlaceRead)
	auth("GET /api/servers/{sid}/files/size", p.handlePlaceSize)
	auth("GET /api/servers/{sid}/files/download", p.handlePlaceDownload)
	auth("GET /api/servers/{sid}/files/zip", p.handlePlaceZip)
	auth("GET /api/servers/{sid}/docker/{project}/files", p.handlePlaces)
	auth("GET /api/servers/{sid}/docker/{project}/files/read", p.handlePlaceRead)
	auth("GET /api/servers/{sid}/docker/{project}/files/size", p.handlePlaceSize)
	auth("GET /api/servers/{sid}/docker/{project}/files/download", p.handlePlaceDownload)
	auth("GET /api/servers/{sid}/docker/{project}/files/zip", p.handlePlaceZip)
	auth("GET /api/servers/{sid}/snapshots", p.handleSnapshots)
	auth("GET /api/servers/{sid}/usage", p.handleUsage)
	auth("POST /api/servers/{sid}/snapshots", p.handleSnapshotAdd)
	auth("PUT /api/servers/{sid}/mail", p.handleMailSetup)
	auth("GET /api/servers/{sid}/mail/status", p.handleMailStatus)
	auth("GET /api/servers/{sid}/mail/logs", p.handleMailLogs)
	auth("POST /api/servers/{sid}/mail/retry", p.handleMailRetry)

	auth("GET /api/mail", p.handleMail)
	auth("POST /api/mail/domains", p.handleMailDomainAdd)
	auth("POST /api/mail/boxes", p.handleMailbox)
	auth("PUT /api/mail/boxes", p.handleMailbox)
	auth("PUT /api/mail/aliases", p.handleMailAlias)
	auth("GET /api/mail/check", p.handleMailCheck)
	auth("POST /api/mail/dns", p.handleMailDNS)

	auth("GET /api/checks", p.handleChecks)
	auth("POST /api/checks", p.handleCheckAdd)
	auth("GET /api/checks/{id}", p.handleCheck)
	auth("PUT /api/checks/{id}", p.handleCheckEdit)

	auth("GET /api/domains", p.handleDomains)
	auth("POST /api/domains", p.handleDomainAdd)
	auth("PUT /api/domains/{id}", p.handleDomainEdit)
	auth("POST /api/domains/{id}/retry", p.handleDomainRetry)
	auth("GET /api/cloudflare", p.handleZones)
	auth("PUT /api/cloudflare/token", p.handleCFToken)
	auth("GET /api/cloudflare/{doid}/records", p.handleRecords)

	auth("GET /api/backups", p.handleBackups)
	auth("POST /api/backups/run", p.handleBackupNow)
	auth("PUT /api/backups/plan", p.handlePlanSave)
	auth("POST /api/backups/stores", p.handleStoreAdd)
	auth("POST /api/backups/stores/{id}/key", p.handleStoreKey)
	auth("POST /api/backups/{id}/copy", p.handleBackupCopy)
	auth("POST /api/backups/{id}/recover", p.handleBackupRecover)
	auth("POST /api/backups/{id}/docker", p.handleDockerRecover)
	auth("GET /api/backups/{id}/download", p.handleBackupDownload)

	auth("GET /api/databases", p.handleDatabases)
	auth("GET /api/databases/{id}/tables", p.handleDBTables)
	auth("GET /api/databases/{id}/rows", p.handleDBRows)
	auth("GET /api/databases/{id}/slow", p.handleDBSlow)
	auth("POST /api/databases/{id}/query", p.handleDBQuery)
	auth("PUT /api/tags", p.handleTags)
	auth("GET /api/links", p.handleLinks)
	auth("GET /api/alerts", p.handleNotify)
	auth("PUT /api/alerts", p.handleNotifySave)
	auth("POST /api/alerts/test", p.handleNotifyTest)

	auth("GET /api/products", p.handleProducts)
	auth("POST /api/products", p.handleProductAdd)
	auth("GET /api/products/{id}", p.handleProduct)
	auth("PUT /api/products/{id}", p.handleProductEdit)
	auth("POST /api/products/{id}/links", p.handleLink)

	auth("GET /api/env", p.handleEnv)
	auth("PUT /api/env", p.handleEnvSave)
	auth("GET /api/env/reveal", p.handleEnvReveal)
	auth("GET /api/env/history", p.handleEnvHistory)
	auth("POST /api/env/rollback", p.handleEnvRollback)
	auth("POST /api/env/export", p.handleEnvExport)
	auth("POST /api/env/open", p.handleEnvOpen)

	auth("GET /api/apps", p.handleApps)
	auth("POST /api/apps", p.handleAppAdd)
	auth("GET /api/apps/{id}", p.handleApp)
	auth("PUT /api/apps/{id}", p.handleAppEdit)
	auth("POST /api/apps/{id}/provision", p.handleAppProvision)
	auth("POST /api/apps/{id}/deploy", p.handleDeploy)
	auth("POST /api/apps/{id}/rollback", p.handleRollback)
	auth("POST /api/apps/{id}/restart", p.handleRestart)
	auth("POST /api/apps/{id}/protect", p.handleAppProtect)
	auth("POST /api/apps/{id}/restore", p.handleAppRestore)
	auth("GET /api/apps/{id}/logs", p.handleAppLogs)

	auth("POST /api/apps/{id}/url", p.handleAppURL)
	auth("POST /api/apps/{id}/database", p.handleDatabaseAdd)

	auth("GET /api/apps/{id}/files", p.handleFiles)
	auth("GET /api/apps/{id}/zip", p.handleFileZip)
	auth("POST /api/apps/{id}/unzip", p.handleFileUnzip)
	auth("GET /api/apps/{id}/image", p.handleFileImage)
	auth("GET /api/apps/{id}/file", p.handleFileRead)
	auth("PUT /api/apps/{id}/file", p.handleFileSave)
	auth("GET /api/apps/{id}/download", p.handleFileDownload)
	auth("POST /api/apps/{id}/upload", p.handleFileUpload)
	auth("POST /api/apps/{id}/folder", p.handleMkdir)
	auth("POST /api/apps/{id}/rename", p.handleRename)
	auth("GET /api/apps/{id}/search", p.handleSearch)
	auth("GET /api/apps/{id}/trash", p.handleTrash)
	auth("POST /api/apps/{id}/trash/restore", p.handleTrashRestore)

	auth("GET /api/jobs", p.handleJobs)
	auth("GET /api/jobs/{id}/stream", p.handleJobStream)
	auth("POST /api/jobs/{id}/cancel", p.handleJobCancel)

	// The only two routes that lead to a destructive action.
	auth("POST /api/confirm", p.handlePreview)
	auth("POST /api/confirm/run", p.handleConfirm)

	auth("GET /api/do", p.handleDO)
	auth("PUT /api/do/token", p.handleDOToken)
	auth("GET /api/do/options", p.handleDropletOptions)
	auth("POST /api/do/droplets", p.handleDropletAdd)
	auth("GET /api/do/apps/{doid}", p.handleDOApp)
	auth("POST /api/do/apps/{doid}/{act}", p.handleDOAction)
	auth("GET /api/do/apps/{doid}/logs", p.handleDOLogs)
	auth("GET /api/do/apps/{doid}/follow", p.handleDOFollow)
	auth("GET /api/do/apps/{doid}/console", p.handleDOConsole)
	auth("GET /api/do/databases/{doid}", p.handleDOCluster)

	open("/api/", func(http.ResponseWriter, *http.Request) error { return errNotFound })
	mux.Handle("/", uiHandler(ui))

	csrf := http.NewCrossOriginProtection()
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.fail(w, r, userErr(http.StatusForbidden, "Requests from other sites aren't allowed."))
	}))
	guarded := csrf.Handler(mux)
	fence := &access{url: p.cfg.AccessURL, aud: p.cfg.AccessAUD}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		ip := p.realIP(r)
		if !p.mayOpen(ip) && r.URL.Path != "/healthz" {
			http.Error(w, "Not allowed from this address: "+ip.String()+"\nIf you should have access, send this address to the owner of the panel.", http.StatusForbidden)
			return
		}
		if p.cfg.AccessURL != "" && r.URL.Path != "/healthz" {
			if err := fence.check(r); err != nil {
				p.Log.Warn("refused by the Cloudflare Access check", "ip", ip, "err", err)
				http.Error(w, "Open the panel through Cloudflare Access.", http.StatusForbidden)
				return
			}
		}
		guarded.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ipKey{}, ip.String())))
	})
}

// uiHandler serves the built UI. Unknown paths get the app, which routes itself.
func uiHandler(ui fs.FS) http.Handler {
	files := http.FileServerFS(ui)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name != "" {
			if in, err := fs.Stat(ui, name); err == nil && !in.IsDir() {
				if strings.HasPrefix(name, "assets/") { // names carry a content hash
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
				return
			}
		}
		b, err := fs.ReadFile(ui, "index.html")
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "The web UI isn't built. Run make web.", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(b)
	})
}

// --- live updates (server-sent events)

type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newSSE(w http.ResponseWriter) *sse {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	s := &sse{w, http.NewResponseController(w)}
	_ = s.rc.SetWriteDeadline(time.Time{})
	return s
}

func (s *sse) sendRaw(name string, d json.RawMessage) {
	_ = s.rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, d)
	_ = s.rc.Flush()
}

func (s *sse) send(name string, v any) {
	if d, err := json.Marshal(v); err == nil {
		s.sendRaw(name, d)
	}
}

func (s *sse) follow(ctx context.Context, ch <-chan event, fn func(event) bool) error {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			_ = s.rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			fmt.Fprint(s.w, ": ping\n\n")
			if s.rc.Flush() != nil {
				return nil
			}
		case e := <-ch:
			if !fn(e) {
				return nil
			}
		}
	}
}

func (p *Panel) handleLive(w http.ResponseWriter, r *http.Request, s *session) error {
	ch, stop := p.bus.subscribe(func(t string) bool { return !strings.Contains(t, ":") })
	defer stop()
	st := newSSE(w)
	st.send("ready", true)
	// Sign-out and expiry have to end open streams too.
	next := time.Now().Add(time.Minute)
	return st.follow(r.Context(), ch, func(e event) bool {
		if time.Now().After(next) {
			next = time.Now().Add(time.Minute)
			// Somebody whose limit came or went starts over with the right one.
			if again, err := p.session(r); err != nil || again == nil || again.Limited != s.Limited {
				return false
			}
		}
		if p.mayHear(r.Context(), s.Name, e) {
			st.sendRaw(e.Topic, e.Data)
		}
		return true
	})
}

func (p *Panel) handleState(w http.ResponseWriter, r *http.Request) error {
	need, err := p.needsSetup(r.Context())
	if err != nil {
		return err
	}
	s, err := p.session(r)
	if err != nil {
		return err
	}
	out := map[string]any{"setup": need, "user": nil}
	if s != nil {
		out["user"], out["version"], out["elevated"] = s.User, p.cfg.Version, s.elevated
	}
	return reply(w, out)
}

func (p *Panel) handleAudit(w http.ResponseWriter, r *http.Request, s *session) error {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	l, err := p.auditList(r.Context(), before, 100)
	if err != nil {
		return err
	}
	return reply(w, l)
}
