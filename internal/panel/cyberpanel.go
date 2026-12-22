package panel

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Servers that run CyberPanel can be managed through it. Connecting it is a
// permission per server: the agent then passes on these few actions, also on a
// watch-only server, and CyberPanel carries them out. The panel stores nothing
// about it. What CyberPanel says is always read fresh.

func (p *Panel) cyberServer(r *http.Request) (*Server, error) {
	sv, err := p.server(r.Context(), r.PathValue("sid"))
	if err == nil && sv.Destroyed != 0 {
		err = userErr(http.StatusConflict, sv.Name+" was destroyed.")
	}
	return sv, err
}

func (p *Panel) handleCyber(w http.ResponseWriter, r *http.Request, s *session) error {
	var out wire.CyberStatus
	if err := p.quick(r.Context(), r.PathValue("sid"), wire.OpCyber, nil, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleCyberConnect(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Token, Code string }](r)
	if err != nil {
		return err
	}
	if !s.canDestroy() {
		return userErr(http.StatusForbidden, "Only owners and admins can do this.")
	}
	sv, err := p.cyberServer(r)
	if err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	if err := p.quick(r.Context(), sv.ID, wire.OpCyberConnect, wire.CyberConnect{Token: in.Token}, nil); err != nil {
		return err
	}
	p.log(r, s, "cyberpanel.connect", sv.Name, "")
	return reply(w, nil)
}

func (p *Panel) handleCyberDisconnect(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, err := p.cyberServer(r)
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), sv.ID, wire.OpCyberDisconnect, nil, nil); err != nil {
		return err
	}
	p.log(r, s, "cyberpanel.disconnect", sv.Name, "")
	return reply(w, nil)
}

func (p *Panel) cyberSites(ctx context.Context, server string) (*wire.CyberSites, error) {
	var out wire.CyberSites
	return &out, p.within(ctx, 70*time.Second, server, wire.OpCyberSites, nil, &out)
}

func (p *Panel) handleCyberSites(w http.ResponseWriter, r *http.Request, s *session) error {
	out, err := p.cyberSites(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) cyberBoxes(ctx context.Context, server, domain string) ([]wire.CyberBox, error) {
	out := []wire.CyberBox{}
	return out, p.quick(ctx, server, wire.OpCyberBoxes, wire.CyberDomain{Domain: domain}, &out)
}

func (p *Panel) handleCyberBoxes(w http.ResponseWriter, r *http.Request, s *session) error {
	out, err := p.cyberBoxes(r.Context(), r.PathValue("sid"), r.URL.Query().Get("domain"))
	if err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleCyberSiteAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		wire.CyberSiteAdd
		DNS bool
	}](r)
	if err != nil {
		return err
	}
	in.Domain, in.Email = cleanHost(in.Domain), strings.ToLower(strings.TrimSpace(in.Email))
	if err := in.CyberSiteAdd.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	sv, err := p.cyberServer(r)
	if err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "cyberpanel", Title: "Add " + in.Domain + " in CyberPanel on " + sv.Name, ServerID: sv.ID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if in.DNS { // first, because CyberPanel asks for the certificate at the end
				if err := step(out, "DNS", func(line func(string)) error {
					return p.pointHost(ctx, sv.ID, in.Domain, "Change that record in Cloudflare yourself, or add the site without DNS.", line)
				}); err != nil {
					return err
				}
			}
			const name = "CyberPanel sets up the site"
			out(wire.Progress{Step: name})
			if err := p.call(ctx, sv.ID, wire.OpCyberSiteAdd, in.CyberSiteAdd, nil, progress(out)); err != nil {
				return err
			}
			out(wire.Progress{Step: name, Done: true})
			return nil
		})
	if err != nil {
		return err
	}
	p.log(r, s, "cyberpanel.site.add", in.Domain, sv.Name)
	return reply(w, job)
}

func (p *Panel) handleCyberSSL(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.CyberDomain](r)
	if err != nil {
		return err
	}
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	sv, err := p.cyberServer(r)
	if err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "cyberpanel", Title: "Issue SSL for " + in.Domain + " in CyberPanel", ServerID: sv.ID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			return step(out, "CyberPanel asks for the certificate", func(line func(string)) error {
				var c wire.CyberCert
				if err := p.call(ctx, sv.ID, wire.OpCyberSSL, in, &c, nil); err != nil {
					return err
				}
				line("It works until " + when(c.Until))
				return nil
			})
		})
	if err != nil {
		return err
	}
	p.log(r, s, "cyberpanel.ssl", in.Domain, sv.Name)
	return reply(w, job)
}

// handleCyberBox adds a mailbox, or gives one a new password.
func (p *Panel) handleCyberBox(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[wire.CyberBox](r)
	if err != nil {
		return err
	}
	in.New, in.Address = r.Method == http.MethodPost, strings.ToLower(strings.TrimSpace(in.Address))
	if err := in.Validate(); err != nil {
		return userErr(400, sentence(err))
	}
	if in.Password == "" {
		return userErr(400, "Enter a password.")
	}
	sv, err := p.cyberServer(r)
	if err != nil {
		return err
	}
	if err := p.within(r.Context(), 70*time.Second, sv.ID, wire.OpCyberBoxSave, in, nil); err != nil {
		return err
	}
	act := "cyberpanel.box.password"
	if in.New {
		act = "cyberpanel.box.add"
	}
	p.log(r, s, act, in.Address, sv.Name)
	return reply(w, nil)
}

// --- deleting. Targets are "<server id>:<domain or address>".

func (p *Panel) cyberTarget(ctx context.Context, target string) (*Server, string, error) {
	id, what, _ := strings.Cut(target, ":")
	sv, err := p.server(ctx, id)
	return sv, what, err
}

func previewCyberBoxDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, box, err := p.cyberTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	_, domain, _ := strings.Cut(box, "@")
	l, err := p.cyberBoxes(ctx, sv.ID, domain)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(l, func(b wire.CyberBox) bool { return b.Address == box }) {
		return nil, errNotFound
	}
	return &Preview{Title: "Delete the mailbox " + box, Type: box, Verb: "Delete mailbox", TwoFA: true,
		Goes:  []string{"The mailbox " + box + " in CyberPanel on " + sv.Name + ", with all its mail"},
		Notes: []string{"CyberPanel deletes it for good. The panel has no trash or backup for it.", "Mail sent to it from now on is refused."}}, nil
}

func runCyberBoxDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, box, err := p.cyberTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return nil, p.within(ctx, 70*time.Second, sv.ID, wire.OpCyberBoxDelete, wire.CyberBox{Address: box}, nil)
}

// findCyberSite looks up a website or child domain; parent is set for a child.
func findCyberSite(l *wire.CyberSites, domain string) (site *wire.CyberSite, parent string) {
	for i := range l.Sites {
		s := &l.Sites[i]
		if s.Domain == domain {
			return s, ""
		}
		for j := range s.Children {
			if s.Children[j].Domain == domain {
				return &s.Children[j], s.Domain
			}
		}
	}
	return nil, ""
}

func previewCyberSiteDelete(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, domain, err := p.cyberTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	l, err := p.cyberSites(ctx, sv.ID)
	if err != nil {
		return nil, err
	}
	site, parent := findCyberSite(l, domain)
	if site == nil {
		return nil, errNotFound
	}
	pv := &Preview{Title: "Delete " + domain, Type: domain, Verb: "Delete website", TwoFA: true,
		Goes:  []string{"The website " + domain + " in CyberPanel on " + sv.Name, "Its files in /home/" + domain, "Its databases, and its DNS zone in CyberPanel if it has one"},
		Notes: []string{"CyberPanel deletes it for good. The panel has no trash or backup for it, so make a backup in CyberPanel or a snapshot of the droplet first."}}
	if parent != "" {
		pv.Verb = "Delete child domain"
		pv.Goes = []string{domain + " stops answering on " + sv.Name}
		pv.Notes = []string{"CyberPanel is asked to leave its files where they are, in the folder of " + parent + "."}
	}
	for _, c := range site.Children {
		pv.Goes = append(pv.Goes, "Its child domain "+c.Domain)
	}
	for _, d := range append([]wire.CyberSite{*site}, site.Children...) {
		boxes, err := p.cyberBoxes(ctx, sv.ID, d.Domain)
		if err != nil {
			return nil, err
		}
		for _, b := range boxes {
			pv.Goes = append(pv.Goes, "The mailbox "+b.Address+" with all its mail")
		}
	}
	pv.Notes = append(pv.Notes, "Records in Cloudflare stay.")
	return pv, nil
}

func runCyberSiteDelete(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, domain, err := p.cyberTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	l, err := p.cyberSites(ctx, sv.ID)
	if err != nil {
		return nil, err
	}
	site, parent := findCyberSite(l, domain)
	if site == nil {
		return nil, errNotFound
	}
	return p.start(Job{Kind: "cyberpanel", Title: fmt.Sprintf("Delete %s in CyberPanel on %s", domain, sv.Name), ServerID: sv.ID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			return step(out, "CyberPanel deletes "+domain, func(func(string)) error {
				return p.call(ctx, sv.ID, wire.OpCyberSiteDelete, wire.CyberDomain{Domain: domain, Child: parent != ""}, nil, nil)
			})
		})
}
