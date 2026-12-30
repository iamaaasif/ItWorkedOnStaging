package panel

import (
	"fmt"
	"net/http"
	"strings"
)

type Alert struct {
	Level string `json:"level"` // error or warning
	Title string `json:"title"`
	Text  string `json:"text"`
	Link  string `json:"link"`
}

func (p *Panel) handleOverview(w http.ResponseWriter, r *http.Request, s *session) error {
	ctx := r.Context()
	servers, err := p.servers(ctx, "")
	if err != nil {
		return err
	}
	products, err := p.products(ctx)
	if err != nil {
		return err
	}
	activity, err := p.auditList(ctx, 0, 12)
	if err != nil {
		return err
	}
	do := p.doFor(ctx)
	more, err := p.moreAlerts(ctx)
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"servers": servers, "products": products, "activity": activity, "do": do,
		"alerts": sortAlerts(append(alerts(servers, products, do), more...))})
}

// alerts works out what needs a look, worst first.
func alerts(servers []Server, products []Product, do doData) []Alert {
	bad, warn := []Alert{}, []Alert{}
	for _, s := range servers {
		link := "/servers/" + s.ID
		if s.Destroyed != 0 {
			if s.Apps > 0 {
				warn = append(warn, Alert{"warning", fmt.Sprintf("%d apps of %s need a new server", s.Apps, s.Name), "Its droplet was destroyed. Recover them from their backups.", link})
			}
			continue
		}
		if s.Enrolled && !s.Online {
			bad = append(bad, Alert{"error", s.Name + " is offline", "Its apps keep running, but the panel can't reach it.", link})
			continue
		}
		if m := s.Metrics; m != nil {
			for _, d := range m.Down {
				if c, ok := strings.CutPrefix(d, "docker container "); ok {
					bad = append(bad, Alert{"error", c + " is failing on " + s.Name, "This container keeps restarting or fails its health check.", link + "/docker"})
					continue
				}
				bad = append(bad, Alert{"error", d + " is down on " + s.Name, "It stopped and didn't come back by itself.", link})
			}
			if m.Reboot {
				warn = append(warn, Alert{"warning", s.Name + " needs a restart", "Updates are installed but wait for it.", link + "/setup"})
			}
		}
		if s.Outdated {
			warn = append(warn, Alert{"warning", s.Name + " has an old agent", "Update it from the server's page.", link})
		}
		if m := s.Metrics; m != nil && m.DiskTotal > 0 && m.MemTotal > 0 {
			switch d := 100 * m.DiskUsed / m.DiskTotal; {
			case d >= 95:
				bad = append(bad, Alert{"error", fmt.Sprintf("%s disk at %d%%", s.Name, d), "Almost full. Deploys and databases will start to fail.", link})
			case d >= 85:
				warn = append(warn, Alert{"warning", fmt.Sprintf("%s disk at %d%%", s.Name, d), "Getting full.", link})
			}
			if m := 100 * m.MemUsed / m.MemTotal; m >= 90 {
				warn = append(warn, Alert{"warning", fmt.Sprintf("%s memory at %d%%", s.Name, m), "Apps may be stopped if it runs out.", link})
			}
		}
	}
	for _, v := range products {
		for _, a := range v.Apps {
			link := fmt.Sprintf("/apps/%d", a.ID)
			if a.Last != nil && a.Last.Status == "failed" {
				bad = append(bad, Alert{"error", a.Name + " deploy failed", a.Last.Error, link})
			}
			if a.EnvPending {
				warn = append(warn, Alert{"warning", a.Name + " has env changes waiting", "They apply at the next restart or deploy.", link + "/env"})
			}
		}
	}
	for _, a := range do.Apps {
		if a.InProgress == nil && a.Pinned != nil {
			warn = append(warn, Alert{"warning", a.Spec.Name + " is pinned to a rollback", "New deploys are blocked until you keep it or undo it.", "/platform/" + a.ID})
		}
	}
	for _, d := range do.Databases {
		if d.Status != "online" {
			warn = append(warn, Alert{"warning", d.Name + " database is " + d.Status, "Reported by DigitalOcean.", "/platform"})
		}
	}
	if do.Error != "" {
		warn = append(warn, Alert{"warning", "DigitalOcean sync has a problem", do.Error, "/settings"})
	}
	return append(bad, warn...)
}
