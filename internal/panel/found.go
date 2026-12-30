package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Apps that ran under PM2 or systemd before the panel came. They stay there;
// the panel keeps only how to update them.

func (p *Panel) runList(ctx context.Context, server string) (*Server, []wire.RunApp, error) {
	sv, err := p.server(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	var l []wire.RunApp
	err = tooOld(sv, p.quick(ctx, sv.ID, wire.OpRunList, nil, &l))
	return sv, l, err
}

func runRef(q url.Values) (wire.RunRef, error) {
	r := wire.RunRef{Runner: q.Get("runner"), Home: q.Get("home"), Name: q.Get("name")}
	if err := r.Validate(); err != nil {
		return r, userErr(400, sentence(err))
	}
	return r, nil
}

func (p *Panel) runSpec(ctx context.Context, server string, r wire.RunRef) (*wire.RunSpec, error) {
	var text string
	err := p.db.QueryRowContext(ctx, "SELECT spec FROM run_apps WHERE server_id=? AND runner=? AND home=? AND name=?", server, r.Runner, r.Home, r.Name).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := &wire.RunSpec{}
	return s, json.Unmarshal([]byte(text), s)
}

type runApp struct {
	wire.RunApp
	Spec *wire.RunSpec `json:"spec"`
}

func (p *Panel) handleRuns(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, l, err := p.runList(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	out := make([]runApp, len(l))
	for i, x := range l {
		spec, err := p.runSpec(r.Context(), sv.ID, x.RunRef)
		if err != nil {
			return err
		}
		out[i] = runApp{x, spec}
	}
	return reply(w, out)
}

func (p *Panel) handleRunLogs(w http.ResponseWriter, r *http.Request, s *session) error {
	ref, err := runRef(r.URL.Query())
	if err != nil {
		return err
	}
	return p.streamLines(w, r, r.PathValue("sid"), wire.OpRunLogs, ref)
}

func (p *Panel) handleRunLogZip(w http.ResponseWriter, r *http.Request, s *session) error {
	ref, err := runRef(r.URL.Query())
	if err != nil {
		return err
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	p.log(r, s, "run.log.download", ref.Name, "from "+sv.Name)
	return p.streamFile(w, r, strings.ReplaceAll(ref.Name, "/", "-")+"-logs-"+time.Now().UTC().Format("2006-01-02")+".zip", sv.ID, wire.OpRunLogZip, ref)
}

// handleRunAction starts, restarts and reloads. Stopping is a confirmed action.
func (p *Panel) handleRunAction(w http.ResponseWriter, r *http.Request, s *session) error {
	ref, err := runRef(r.URL.Query())
	if err != nil {
		return err
	}
	in, err := decode[struct{ Action string }](r)
	if err != nil {
		return err
	}
	if !slices.Contains([]string{"start", "restart", "reload"}, in.Action) {
		return userErr(400, "Pick start, restart or reload.")
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	if err := p.within(r.Context(), 3*time.Minute, sv.ID, wire.OpRunAction, wire.RunAction{RunRef: ref, Action: in.Action}, nil); err != nil {
		return err
	}
	p.log(r, s, "run."+in.Action, ref.Name, "on "+sv.Name)
	return reply(w, nil)
}

// handleRunSave keeps how an app is updated. The commands run on the server as
// whoever owns the folder, which can be root, so this takes a 2FA code.
func (p *Panel) handleRunSave(w http.ResponseWriter, r *http.Request, s *session) error {
	ref, err := runRef(r.URL.Query())
	if err != nil {
		return err
	}
	in, err := decode[struct {
		Spec wire.RunSpec
		Code string
	}](r)
	if err != nil {
		return err
	}
	if err := in.Spec.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	spec, _ := json.Marshal(in.Spec)
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO run_apps(server_id,runner,home,name,spec) VALUES(?,?,?,?,?) ON CONFLICT DO UPDATE SET spec=excluded.spec",
		sv.ID, ref.Runner, ref.Home, ref.Name, string(spec)); err != nil {
		return err
	}
	p.log(r, s, "run.settings", ref.Name, "on "+sv.Name+": "+strings.Join(in.Spec.Commands, " && "))
	return reply(w, nil)
}

func (p *Panel) handleRunUpdate(w http.ResponseWriter, r *http.Request, s *session) error {
	ref, err := runRef(r.URL.Query())
	if err != nil {
		return err
	}
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	if err := p.manageable(sv); err != nil {
		return err
	}
	spec, err := p.runSpec(r.Context(), sv.ID, ref)
	if err != nil {
		return err
	}
	if spec == nil {
		return userErr(http.StatusConflict, "Save how to update it first.")
	}
	job, err := p.start(Job{Kind: "run", Title: "Update " + ref.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpRunUpdate, wire.RunUpdate{RunRef: ref, Spec: *spec}, nil, progress(out))
	})
	if err != nil {
		return err
	}
	p.log(r, s, "run.update", ref.Name, "on "+sv.Name)
	return reply(w, job)
}

// --- the target is a server and, after a question mark, the app

func (p *Panel) runTarget(ctx context.Context, target string) (*Server, *wire.RunApp, error) {
	server, rest, _ := strings.Cut(target, "?")
	q, err := url.ParseQuery(rest)
	if err != nil {
		return nil, nil, errNotFound
	}
	ref, err := runRef(q)
	if err != nil {
		return nil, nil, err
	}
	sv, l, err := p.runList(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	if err := p.manageable(sv); err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(l, func(x wire.RunApp) bool { return x.RunRef == ref })
	if i < 0 {
		return nil, nil, errNotFound
	}
	return sv, &l[i], nil
}

func previewRunStop(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, x, err := p.runTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Stop " + x.Name + " on " + sv.Name, Type: x.Name, Verb: "Stop", Goes: []string{x.Name + " stops answering"},
		Notes: []string{"Nothing is deleted. It stays off until someone starts it again."}}
	if x.Runner == wire.RunnerSystemd {
		pv.Notes = []string{"Nothing is deleted. It stays off until someone starts it again, or until the server restarts if the service starts by itself."}
	}
	if x.State == "stopped" {
		pv.Block = x.Name + " isn't running."
	}
	return pv, nil
}

func runRunStop(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, x, err := p.runTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return nil, p.within(ctx, 2*time.Minute, sv.ID, wire.OpRunAction, wire.RunAction{RunRef: x.RunRef, Action: "stop"}, nil)
}

func previewRunLogs(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, x, err := p.runTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Empty the log of " + x.Name + " on " + sv.Name, Type: x.Name, Verb: "Empty the log", Goes: []string{"Every line logged so far"},
		Notes: []string{"This can't be undone. Download the log first if you may need it.", "The app keeps running, and older files that were put aside stay."}}
	if !x.LogFiles {
		pv.Block = x.Name + " logs to the server's journal. That is one for all services, and it clears old lines itself."
	} else if x.LogBytes == 0 {
		pv.Block = "The log of " + x.Name + " is empty already."
	}
	return pv, nil
}

func runRunLogs(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, x, err := p.runTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.quick(ctx, sv.ID, wire.OpRunLogDrop, x.RunRef, nil); err != nil {
		return nil, fmt.Errorf("the log wasn't emptied: %w", err)
	}
	return nil, nil
}
