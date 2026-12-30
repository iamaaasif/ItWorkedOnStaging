package panel

import (
	"net/http"
	"path"
	"strconv"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// The file browser of a whole server and of running containers. It only
// reads. Looking around takes an admin. What is in the files takes a fresh 2FA
// code too, as there can be passwords in any of them.

func (p *Panel) place(r *http.Request) (*Server, wire.Place, string, error) {
	q := r.URL.Query()
	at := wire.Place{Path: "/" + wire.CleanRel(q.Get("path"))}
	if at.Path == "/." {
		at.Path = "/"
	}
	if project := r.PathValue("project"); project != "" {
		at.Container = q.Get("container")
		if at.Container == "" {
			return nil, at, "", userErr(400, "Pick a container.")
		}
		if project == "-" { // it isn't part of a Compose app
			project = ""
		}
		at.Project = project
	}
	if at.Validate() != nil {
		return nil, at, "", errNotFound
	}
	// The way here was checked with the route: a server of theirs, or an app.
	sv, err := p.server(noLimit(r.Context()), r.PathValue("sid"))
	if err != nil {
		return nil, at, "", err
	}
	label := at.Path + " on " + sv.Name
	if at.Container != "" {
		label = at.Path + " in " + at.Container + " on " + sv.Name
	}
	return sv, at, label, nil
}

func (s *session) unlocked() error {
	if s.elevated < now() {
		return userErr(http.StatusForbidden, "Enter a 2FA code to see what is in files.")
	}
	return nil
}

func (p *Panel) handlePlaces(w http.ResponseWriter, r *http.Request, s *session) error {
	sv, at, _, err := p.place(r)
	if err != nil {
		return err
	}
	var out wire.FileList
	if err := p.quick(r.Context(), sv.ID, wire.OpPlaceList, at, &out); err != nil {
		return tooOld(sv, err)
	}
	return reply(w, out)
}

func (p *Panel) handlePlaceRead(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := s.unlocked(); err != nil {
		return err
	}
	sv, at, label, err := p.place(r)
	if err != nil {
		return err
	}
	off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	var out wire.FileChunk
	if err := p.quick(r.Context(), sv.ID, wire.OpPlaceRead, wire.PlaceRead{Place: at, Offset: off, Limit: filePiece}, &out); err != nil {
		return tooOld(sv, err)
	}
	if off == 0 {
		p.log(r, s, "file.open", label, "")
	}
	return reply(w, out)
}

func (p *Panel) handlePlaceDownload(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := s.unlocked(); err != nil {
		return err
	}
	sv, at, label, err := p.place(r)
	if err != nil {
		return err
	}
	return p.download(w, r, path.Base(at.Path), func(off int64) (c wire.FileChunk, err error) {
		err = tooOld(sv, p.quick(r.Context(), sv.ID, wire.OpPlaceRead, wire.PlaceRead{Place: at, Offset: off, Limit: filePiece}, &c))
		return
	}, func() { p.log(r, s, "file.download", label, "") })
}

func (p *Panel) handlePlaceSize(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := s.unlocked(); err != nil { // asked for right before a download, which needs it too
		return err
	}
	sv, at, _, err := p.place(r)
	if err != nil {
		return err
	}
	var out wire.PlaceSize
	if err := p.within(r.Context(), wait3, sv.ID, wire.OpPlaceSize, at, &out); err != nil {
		return tooOld(sv, err)
	}
	return reply(w, out)
}

func (p *Panel) handlePlaceZip(w http.ResponseWriter, r *http.Request, s *session) error {
	if err := s.unlocked(); err != nil {
		return err
	}
	sv, at, label, err := p.place(r)
	if err != nil {
		return err
	}
	name := path.Base(at.Path)
	if at.Path == "/" {
		if name = sv.Name; at.Container != "" {
			name = at.Container
		}
	}
	p.log(r, s, "file.download", label, "as a zip")
	return tooOld(sv, p.streamFile(w, r, name+".zip", sv.ID, wire.OpPlaceZip, at))
}
