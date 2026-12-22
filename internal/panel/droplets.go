package panel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

type dropletSize struct {
	Slug      string   `json:"slug"`
	Memory    int      `json:"memory"`
	VCPUs     int      `json:"vcpus"`
	Disk      int      `json:"disk"`
	Monthly   float64  `json:"price_monthly"`
	Regions   []string `json:"regions"`
	Available bool     `json:"available"`
	About     string   `json:"description"`
}

type dropletRegion struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

type sshKey struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (p *Panel) handleDropletOptions(w http.ResponseWriter, r *http.Request, s *session) error {
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	sizes, e1 := all[dropletSize](r.Context(), c, "/v2/sizes", "sizes")
	regions, e2 := all[dropletRegion](r.Context(), c, "/v2/regions", "regions")
	keys, e3 := all[sshKey](r.Context(), c, "/v2/account/keys", "ssh_keys")
	if err := errors.Join(e1, e2, e3); err != nil {
		return userErr(http.StatusBadGateway, strings.Split(err.Error(), "\n")[0])
	}
	return reply(w, map[string]any{"sizes": sizes, "regions": regions, "keys": keys})
}

var reDropName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,58}[a-z0-9])?$`)

// handleDropletAdd makes a droplet that attaches itself. It costs money, so it
// needs a fresh 2FA code.
func (p *Panel) handleDropletAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Name, Region, Size, Image, Code string
		Keys                            []int64
		Backups                         bool
	}](r)
	if err != nil {
		return err
	}
	in.Name = strings.ToLower(strings.TrimSpace(in.Name))
	switch {
	case !s.canDestroy():
		return userErr(http.StatusForbidden, "Only owners and admins can do this.")
	case !reDropName.MatchString(in.Name):
		return userErr(400, "The name can have lower-case letters, digits, dots and dashes.")
	case !reUUID.MatchString(in.Region) || !reUUID.MatchString(in.Size):
		return userErr(400, "Pick a region and a size.")
	case in.Image != "ubuntu-24-04-x64" && in.Image != "ubuntu-22-04-x64":
		return userErr(400, "Pick Ubuntu 24.04 or 22.04.")
	case len(in.Keys) == 0:
		return userErr(400, "Pick at least one SSH key, so you can log in without a password.")
	}
	c, err := p.doClient(r.Context())
	if err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	id := "srv_" + strings.ToLower(base32id(10))
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO servers(id,name,created_at) VALUES(?,?,?)", id, in.Name, now()); err != nil {
		return unique(err, "There is already a server with that name.")
	}
	tok, err := p.newToken(r.Context(), id)
	if err != nil {
		return err
	}
	// The install command works once and only for half an hour, so it doesn't
	// matter that the droplet can read it back later.
	body := map[string]any{"name": in.Name, "region": in.Region, "size": in.Size, "image": in.Image, "ssh_keys": in.Keys, "backups": in.Backups, "monitoring": true, "ipv6": true,
		"tags": []string{"iwos"}, "user_data": "#!/bin/bash\n" + strings.Replace(p.installCommand(tok), "| sudo bash", "| bash", 1) + "\n"}
	var got struct{ Droplet Droplet }
	if err := c.do(r.Context(), "POST", "/v2/droplets", body, &got); err != nil {
		_, _ = p.db.Exec("DELETE FROM servers WHERE id=?", id)
		return err
	}
	if _, err := p.db.Exec("UPDATE servers SET droplet_id=? WHERE id=?", got.Droplet.ID, id); err != nil {
		return err
	}
	p.log(r, s, "droplet.create", in.Name, in.Size+" in "+in.Region)
	go func() { _ = p.refreshDO(p.ctx) }()
	return reply(w, map[string]string{"id": id})
}

type dropletSnapshot struct {
	ID      any     `json:"id"` // a number here, a string in other lists
	Name    string  `json:"name"`
	Created string  `json:"created_at"`
	GB      float64 `json:"size_gigabytes"`
	Backup  bool    `json:"backup"` // made by DigitalOcean, not by a person
}

func (s dropletSnapshot) id() string {
	if f, ok := s.ID.(float64); ok {
		return strconv.FormatInt(int64(f), 10)
	}
	return fmt.Sprint(s.ID)
}

// droplet finds the droplet behind a server and a client to work on it.
func (p *Panel) droplet(ctx context.Context, server string) (*Server, doClient, string, error) {
	sv, err := p.server(ctx, server)
	if err != nil {
		return nil, doClient{}, "", err
	}
	c, err := p.doClient(ctx)
	if err != nil {
		return nil, c, "", err
	}
	if sv.Droplet == nil {
		return nil, c, "", userErr(http.StatusConflict, sv.Name+" isn't a droplet in the connected DigitalOcean account.")
	}
	return sv, c, fmt.Sprintf("/v2/droplets/%d", sv.Droplet.ID), nil
}

func (p *Panel) handleSnapshots(w http.ResponseWriter, r *http.Request, s *session) error {
	_, c, base, err := p.droplet(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	l, err := dropletImages(r.Context(), c, base)
	if err != nil {
		return err
	}
	for i := range l {
		l[i].ID = l[i].id()
	}
	return reply(w, l)
}

// dropletImages lists what a droplet can be restored from: snapshots people
// took, and DigitalOcean's own backups if those are switched on.
func dropletImages(ctx context.Context, c doClient, base string) ([]dropletSnapshot, error) {
	l, err := all[dropletSnapshot](ctx, c, base+"/snapshots", "snapshots")
	if err != nil {
		return nil, err
	}
	b, err := all[dropletSnapshot](ctx, c, base+"/backups", "backups")
	for i := range b {
		b[i].Backup = true
	}
	return append(l, b...), err
}

// dropletAction asks DigitalOcean for something and waits until it is done.
func (p *Panel) dropletAction(ctx context.Context, c doClient, base string, body map[string]any, line func(string)) error {
	var a struct {
		Action struct {
			ID     int64
			Status string
		}
	}
	if err := c.do(ctx, "POST", base+"/actions", body, &a); err != nil {
		return err
	}
	line("DigitalOcean is working on it")
	for {
		switch a.Action.Status {
		case "completed":
			return nil
		case "errored":
			return errors.New("DigitalOcean reports that it failed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.cfg.poll()):
		}
		if err := c.do(ctx, "GET", fmt.Sprintf("%s/actions/%d", base, a.Action.ID), nil, &a); err != nil {
			line("Warning: " + err.Error())
		}
	}
}

func (c Config) poll() time.Duration {
	if c.PrivateIPs { // a test
		return 100 * time.Millisecond
	}
	return 5 * time.Second
}

func snapshotName(sv *Server) string {
	return sv.Name + "-" + time.Now().UTC().Format("2006-01-02-1504")
}

func (p *Panel) handleSnapshotAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, c, base, err := p.droplet(r.Context(), r.PathValue("sid"))
	if err != nil {
		return err
	}
	job, err := p.start(Job{Kind: "snapshot", Title: "Take a snapshot of " + sv.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return step(out, "Snapshot", func(line func(string)) error {
			return p.dropletAction(ctx, c, base, map[string]any{"type": "snapshot", "name": snapshotName(sv)}, line)
		})
	})
	if err != nil {
		return err
	}
	p.log(r, s, "droplet.snapshot", sv.Name, "")
	return reply(w, job)
}

func (p *Panel) snapshotTarget(ctx context.Context, target string) (*Server, doClient, string, *dropletSnapshot, error) {
	server, image, _ := strings.Cut(target, ":")
	sv, c, base, err := p.droplet(ctx, server)
	if err != nil {
		return nil, c, "", nil, err
	}
	l, err := dropletImages(ctx, c, base)
	if err != nil {
		return nil, c, "", nil, err
	}
	for i := range l {
		if l[i].id() == image {
			return sv, c, base, &l[i], nil
		}
	}
	return nil, c, "", nil, errNotFound
}

func previewSnapshotRestore(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, _, _, sn, err := p.snapshotTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Restore " + sv.Name + " from a snapshot", Type: sv.Name, Verb: "Restore the whole server", TwoFA: true,
		Goes:  []string{fmt.Sprintf("The whole disk of %s as it is now: %d apps, their files and local databases, and any mail", sv.Name, sv.Apps), "Everything that changed since " + sn.Name + " was made"},
		Notes: []string{"The server is down while DigitalOcean restores it.", "Take a new snapshot first if there is anything on it you may want back."}}
	if sv.Protected {
		pv.Block = sv.Name + " is protected. Remove the protection first."
	}
	return pv, nil
}

func runSnapshotRestore(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, c, base, sn, err := p.snapshotTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	image, err := strconv.ParseInt(sn.id(), 10, 64)
	if err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "snapshot", Title: "Restore " + sv.Name + " from " + sn.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		return step(out, "Restore", func(line func(string)) error {
			return p.dropletAction(ctx, c, base, map[string]any{"type": "restore", "image": image}, line)
		})
	})
}

func previewDropletDestroy(p *Panel, ctx context.Context, target string) (*Preview, error) {
	sv, _, _, err := p.droplet(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Destroy the droplet " + sv.Droplet.Name, Type: sv.Droplet.Name, Verb: "Destroy droplet", TwoFA: true}
	apps, err := p.apps(ctx, "a.server_id=? AND a.deleted_at=0", sv.ID)
	if err != nil {
		return nil, err
	}
	stores, err := p.stores(ctx)
	if err != nil {
		return nil, err
	}
	m, mailErr := p.mailServer(ctx, sv.ID)
	switch {
	case sv.Protected:
		pv.Block = sv.Name + " is protected. Remove the protection first."
	case sv.Hello.Mode == wire.ModeWatch:
		pv.Block = sv.Name + " is watch-only, so the panel can't back up what is on it. Destroy it in DigitalOcean if you are sure."
	case !sv.Online:
		pv.Block = sv.Name + " is offline, so its apps can't be backed up first."
	case len(stores) == 0 && (len(apps) > 0 || mailErr == nil && len(m.Boxes) > 0):
		pv.Block = "Add a backup destination first. Its apps are backed up before the droplet goes."
	}
	if pv.Block != "" {
		return pv, nil
	}
	pv.Goes = []string{fmt.Sprintf("The droplet %s (%s, $%g a month) and its whole disk", sv.Droplet.Name, sv.IP, sv.Droplet.Size.Monthly)}
	for _, a := range apps {
		pv.Goes = append(pv.Goes, fmt.Sprintf("%s (%s, %s) stops running", a.Name, a.Product, a.Environment))
	}
	ds, err := p.domains(ctx, "d.server_id=?", sv.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		pv.Goes = append(pv.Goes, d.Host+" stops working")
	}
	if mailErr == nil {
		for _, d := range m.Domains {
			pv.Goes = append(pv.Goes, "Mail for "+d.Domain+" stops")
		}
	}
	pv.Notes = []string{"First every app, all mail and the server's settings are backed up, then DigitalOcean takes a snapshot. If any of that fails, the droplet stays.",
		"The snapshot stays in DigitalOcean and costs a little until you delete it there.", "Its apps stay in the panel and can be recovered on another server from their backups.", "The IP address is lost."}
	return pv, nil
}

func runDropletDestroy(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	sv, c, base, err := p.droplet(ctx, target)
	if err != nil {
		return nil, err
	}
	var n int
	if err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE server_id=? AND status='running'", sv.ID).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, userErr(http.StatusConflict, "Something is still running on "+sv.Name+". Wait for that first.")
	}
	return p.start(Job{Kind: "destroy", Title: "Destroy " + sv.Name, ServerID: sv.ID, By: s.Name}, func(ctx context.Context, out func(wire.Progress)) error {
		apps, err := p.apps(ctx, "a.server_id=? AND a.deleted_at=0", sv.ID)
		if err != nil {
			return err
		}
		for i := range apps {
			if err := p.safetyBackup(ctx, &apps[i], "before destroying "+sv.Name, out); err != nil {
				return fmt.Errorf("%s couldn't be backed up, so the droplet stays: %w", apps[i].Name, err)
			}
		}
		stores, err := p.stores(ctx)
		if err != nil {
			return err
		}
		if len(stores) > 0 {
			if err := p.backup(ctx, "server", 0, sv.ID, stores[0].ID, wire.Keep{}, "before destroying "+sv.Name, out); err != nil {
				return fmt.Errorf("the server's settings couldn't be backed up, so the droplet stays: %w", err)
			}
		}
		if m, err := p.mailServer(ctx, sv.ID); err == nil && len(m.Boxes) > 0 {
			if err := p.backup(ctx, "mail", 0, sv.ID, stores[0].ID, wire.Keep{}, "before destroying "+sv.Name, out); err != nil {
				return fmt.Errorf("mail couldn't be backed up, so the droplet stays: %w", err)
			}
		}
		if err := step(out, "Snapshot", func(line func(string)) error {
			return p.dropletAction(ctx, c, base, map[string]any{"type": "snapshot", "name": snapshotName(sv)}, line)
		}); err != nil {
			return err
		}
		return step(out, "Destroy", func(func(string)) error {
			if err := c.do(ctx, "DELETE", base, nil, nil); err != nil {
				return err
			}
			if _, err := p.db.Exec("UPDATE servers SET destroyed_at=?, cert_serial='', cert_next='', token_hash=NULL WHERE id=?", now(), sv.ID); err != nil {
				return err
			}
			if l, ok := p.hub.get(sv.ID); ok {
				l.peer.Close()
			}
			go func() { _ = p.refreshDO(p.ctx) }()
			return nil
		})
	})
}
