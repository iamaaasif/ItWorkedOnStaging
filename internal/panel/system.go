package panel

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// This file has what the panel does to a server as a whole.

func (p *Panel) handleStack(w http.ResponseWriter, r *http.Request, s *session) error {
	var out wire.Stack
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpStackInfo, nil, &out); err != nil {
		return err
	}
	return reply(w, out)
}

// serverJob starts a job for a server that may be changed.
func (p *Panel) serverJob(w http.ResponseWriter, r *http.Request, s *session, kind, title, detail string, fn func(ctx context.Context, sv *Server, out func(wire.Progress)) error) error {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	job, err := p.start(Job{Kind: kind, Title: title + " " + sv.Name, ServerID: sv.ID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error { return fn(ctx, sv, out) })
	if err != nil {
		return err
	}
	p.log(r, s, "server."+kind, sv.Name, detail)
	return reply(w, job)
}

func (p *Panel) handleStackInstall(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.Stack](r)
	if err != nil {
		return err
	}
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	return p.serverJob(w, r, s, "install", "Install software on", strings.Join(in.PHP, ", "), func(ctx context.Context, sv *Server, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpStackInstall, wire.StackInstall{Stack: in}, nil, progress(out))
	})
}

func (p *Panel) handleSecurity(w http.ResponseWriter, r *http.Request, s *session) error {
	var out wire.Security
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpSecurity, nil, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleSecuritySave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.Security](r)
	if err != nil {
		return err
	}
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	from := strings.Join(in.SSHFrom, " ")
	if from == "" {
		from = "anywhere"
	}
	what := fmt.Sprintf("firewall %t, web %s, SSH on port %d from %s, keys only %t", in.Firewall, in.Web, in.SSHPort, from, in.SSHKeysOnly)
	return p.serverJob(w, r, s, "security", "Apply the settings of", what, func(ctx context.Context, sv *Server, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpSecurityApply, in, nil, progress(out))
	})
}

// handleGuard also says which address is asking, so people can keep themselves
// from being blocked.
func (p *Panel) handleGuard(w http.ResponseWriter, r *http.Request, s *session) error {
	var out wire.Guard
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpGuard, nil, &out); err != nil {
		return err
	}
	return reply(w, map[string]any{"guard": out, "you": clientIP(r)})
}

func (p *Panel) handleGuardSave(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.Guard](r)
	if err != nil {
		return err
	}
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	return p.serverJob(w, r, s, "guard", "Change break-in protection on", fmt.Sprintf("on %t: %s", in.On, strings.Join(in.Jails, ", ")), func(ctx context.Context, sv *Server, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpGuardApply, in, nil, progress(out))
	})
}

func (p *Panel) handleGuardBan(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.GuardBan](r)
	if err != nil {
		return err
	}
	in.IP = strings.TrimSpace(in.IP)
	if !wire.ValidIP(in.IP) {
		return userErr(400, "Enter an address such as 203.0.113.4.")
	}
	if in.Ban && in.IP == clientIP(r) {
		return userErr(http.StatusConflict, "That is your own address.")
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), sv.ID, wire.OpGuardBan, in, nil); err != nil {
		return err
	}
	act := "guard.unban"
	if in.Ban {
		act = "guard.ban"
	}
	p.log(r, s, act, sv.Name, in.IP+" in "+in.Jail)
	return reply(w, nil)
}

func (p *Panel) handleSurvey(w http.ResponseWriter, r *http.Request, s *session) error {
	var out wire.Survey
	if err := p.within(r.Context(), time.Minute, r.PathValue("sid"), wire.OpSurvey, nil, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) setMode(ctx context.Context, server, mode string) error {
	if err := p.quick(ctx, server, wire.OpModeSet, wire.Mode{Mode: mode}, nil); err != nil {
		return err
	}
	_, err := p.db.ExecContext(ctx, "UPDATE servers SET hello=json_set(hello,'$.mode',?) WHERE id=?", mode, server)
	p.bus.publish("server", map[string]any{"id": server, "online": true})
	return err
}

// handleWatch makes a server watch-only. Going back is a confirmed action.
func (p *Panel) handleWatch(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if sv.Apps > 0 {
		return userErr(http.StatusConflict, sv.Name+" already runs apps from this panel.")
	}
	if err := p.setMode(r.Context(), sv.ID, wire.ModeWatch); err != nil {
		return err
	}
	p.log(r, s, "server.watch", sv.Name, "")
	return reply(w, nil)
}

func previewManage(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, err := p.server(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Allow changes on " + sv.Name, Type: sv.Name, Verb: "Allow changes", TwoFA: true, Goes: []string{"The guarantee that the panel changes nothing on " + sv.Name}}
	if !sv.Hello.Supported {
		pv.Block = "The panel can only change servers with Ubuntu 22.04 or 24.04. This one runs " + sv.Hello.OS + ", so it can only be watched."
		return pv, nil
	}
	var f wire.Survey
	if err := p.within(ctx, time.Minute, sv.ID, wire.OpSurvey, nil, &f); err != nil {
		return nil, err
	}
	pv.Notes = []string{"Nothing changes right now. From then on, what you do in the panel is carried out on this server.",
		fmt.Sprintf("%d sites, %d apps and %d databases that the panel didn't make are on it. It never edits or deletes those by itself. Docker apps can then be deployed, restarted and restored from their page.", len(f.Sites), len(f.Apps), len(f.Databases))}
	pv.Notes = append(pv.Notes, f.Notes...)
	pv.Notes = append(pv.Notes, "Take a snapshot of the droplet first.")
	return pv, nil
}

func runManage(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	return nil, p.setMode(ctx, target, wire.ModeManage)
}

func previewReboot(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, err := p.server(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.manageable(sv); err != nil {
		return nil, err
	}
	return &Preview{Title: "Restart " + sv.Name, Type: sv.Name, Verb: "Restart server", Goes: []string{fmt.Sprintf("Everything on %s for a minute or two, including its %d apps", sv.Name, sv.Apps)},
		Notes: []string{"Apps, sites and mail start again by themselves."}}, nil
}

func runReboot(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	return nil, p.quick(ctx, target, wire.OpReboot, nil, nil)
}

func (p *Panel) handleAgentUpdate(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	arch := sv.Hello.Arch
	if arch != "amd64" && arch != "arm64" {
		return userErr(http.StatusConflict, "The server's kind of processor isn't known yet.")
	}
	b, err := os.ReadFile(filepath.Join(p.cfg.AgentDir, "iwos-agent-linux-"+arch))
	if err != nil {
		return userErr(http.StatusConflict, "The panel has no agent for "+arch+". Build it with make agent.")
	}
	var n int
	if err := p.db.QueryRowContext(r.Context(), "SELECT count(*) FROM jobs WHERE server_id=? AND status='running'", sv.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return userErr(http.StatusConflict, "Something is still running on "+sv.Name+". Update it after that.")
	}
	h := sha256.Sum256(b)
	// The signature's file names the version, which is part of what is signed.
	line, err := os.ReadFile(filepath.Join(p.cfg.AgentDir, "iwos-agent-linux-"+arch+".sig"))
	version, sig64, _ := strings.Cut(strings.TrimSpace(string(line)), " ")
	sig, sigErr := base64.StdEncoding.DecodeString(sig64)
	if err != nil || sigErr != nil || len(sig) == 0 {
		return userErr(http.StatusConflict, "The panel's agent for "+arch+" isn't signed. Build it with make agent.")
	}
	job, err := p.start(Job{Kind: "update", Title: "Update the agent on " + sv.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return step(out, "Update", func(line func(string)) error {
			before, _ := p.hub.get(sv.ID)
			if err := p.within(ctx, wait3, sv.ID, wire.OpAgentUpdate, wire.AgentUpdate{SHA256: hex.EncodeToString(h[:]), Version: version, Sig: sig}, nil); err != nil {
				return err
			}
			line("Installed. Waiting for it to come back; apps keep running.")
			for range 120 {
				if l, ok := p.hub.get(sv.ID); ok && l.peer != before.peer {
					line("The new agent is connected")
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
				}
			}
			return errors.New("the new agent didn't connect; the server goes back to the old one by itself within three minutes")
		})
	})
	if err != nil {
		return err
	}
	p.log(r, s, "server.update", sv.Name, "agent "+p.cfg.Version)
	return reply(w, job)
}
