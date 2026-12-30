package panel

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func (p *Panel) readImages(ctx context.Context, server string) (*Server, *wire.DockerImages, error) {
	sv, err := p.server(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	var l wire.DockerImages
	return sv, &l, tooOld(sv, p.quick(ctx, sv.ID, wire.OpDockerImages, nil, &l))
}

func (p *Panel) handleDockerImages(w http.ResponseWriter, r *http.Request, s *session) error {
	_, l, err := p.readImages(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	return reply(w, l)
}

func shortImage(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	return id[:min(12, len(id))]
}

// --- the target is a server

func previewDockerClean(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, l, err := p.readImages(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.manageable(sv); err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Remove old images on " + sv.Name, Type: sv.Name, Verb: "Remove images"}
	n, local, bytes := 0, 0, int64(0)
	for _, x := range l.Images {
		if x.Keep != "" {
			continue
		}
		n, bytes = n+1, bytes+x.Bytes
		name := strings.Join(x.Names, ", ")
		if name == "" {
			name = "Without a name, " + shortImage(x.ID)
		}
		if x.Local {
			local++
			name += " (not from a registry)"
		}
		pv.Goes = append(pv.Goes, fmt.Sprintf("%s, %s, built %s", name, size(x.Bytes), when(x.At)))
	}
	if n == 0 && l.Cache == 0 {
		pv.Block = "Every image on " + sv.Name + " is in use or kept for going back."
		return pv, nil
	}
	if l.Cache > 0 {
		pv.Goes = append(pv.Goes, "What building images left behind, "+size(l.Cache))
	}
	pv.Notes = []string{fmt.Sprintf("%d images of up to %s. Images share parts, so less may come free.", n, size(bytes)),
		"Containers, volumes and data stay. So do images that a container uses, even a stopped one, and the versions that apps can go back to."}
	if local > 0 {
		pv.TwoFA = true
		pv.Notes = append(pv.Notes, fmt.Sprintf("%d of them didn't come from a registry, so they can't be downloaded again.", local))
	} else if n > 0 {
		pv.Notes = append(pv.Notes, "They came from a registry. Docker downloads one again when it's needed, as long as the registry still has it.")
	}
	return pv, nil
}

func runDockerClean(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, l, err := p.readImages(ctx, target)
	if err != nil {
		return nil, err
	}
	req := wire.DockerClean{Cache: l.Cache > 0}
	for _, x := range l.Images {
		if x.Keep == "" {
			req.IDs = append(req.IDs, x.ID)
		}
	}
	return p.start(Job{Kind: "docker", Title: "Remove old images on " + sv.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return p.call(ctx, sv.ID, wire.OpDockerClean, req, nil, progress(out))
	})
}
