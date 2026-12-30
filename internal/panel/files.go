package panel

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const filePiece = 512 << 10

func (p *Panel) handleFiles(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	var out wire.FileList
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileList, wire.FileRef{App: a.Name, Path: r.URL.Query().Get("path")}, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleFileRead(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	off, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	var out wire.FileChunk
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileRead, wire.FileRead{App: a.Name, Path: q.Get("path"), Offset: off, Limit: filePiece}, &out); err != nil {
		return err
	}
	return reply(w, out)
}

// sendFile streams src to a server in pieces.
func (p *Panel) sendFile(ctx context.Context, a *App, w wire.FileWrite, src io.Reader) error {
	w.App = a.Name
	if w.Upload == "" {
		w.Upload = hex.EncodeToString(random(12))
	}
	last := !w.More // the browser sends big files in several requests
	// Always one piece ahead, so the last one can be marked as such.
	cur, next := make([]byte, filePiece), make([]byte, filePiece)
	n, err := io.ReadFull(src, cur)
	for {
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return userErr(400, "The upload was cut off.")
		}
		m := 0
		if err == nil {
			m, err = io.ReadFull(src, next)
		}
		w.Data, w.Final = cur[:n], m == 0 && last
		if m == 0 && err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return userErr(400, "The upload was cut off.")
		}
		if e := p.quick(ctx, a.ServerID, wire.OpFileWrite, w, nil); e != nil {
			return e
		}
		if m == 0 {
			return nil
		}
		w.Offset += int64(n)
		cur, next, n = next, cur, m
	}
}

func (p *Panel) handleFileSave(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct {
		Path, Text, IfSum string
		Create            bool
	}](r)
	if err != nil {
		return err
	}
	if len(in.Text) > wire.MaxEdit {
		return userErr(400, "Files up to 512 KB can be edited here. Upload bigger ones.")
	}
	req := wire.FileWrite{App: a.Name, Path: in.Path, Upload: hex.EncodeToString(random(12)), Data: []byte(in.Text), Final: true, IfSum: in.IfSum, NewOnly: in.Create}
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileWrite, req, nil); err != nil {
		return err
	}
	p.log(r, s, "file.save", a.Name, wire.CleanRel(in.Path))
	return reply(w, nil)
}

func (p *Panel) handleFileUpload(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(30 * time.Minute))
	_ = rc.SetWriteDeadline(time.Now().Add(31 * time.Minute))
	q := r.URL.Query()
	f := wire.FileWrite{Path: q.Get("path"), NewOnly: q.Get("replace") != "1", Upload: q.Get("upload"), More: q.Get("more") == "1"}
	if f.Upload != "" {
		if f.Offset, err = strconv.ParseInt(q.Get("offset"), 10, 64); err != nil || f.Offset < 0 {
			return errNotFound
		}
	}
	if err := p.sendFile(r.Context(), a, f, r.Body); err != nil {
		return err
	}
	if f.More {
		return reply(w, nil)
	}
	p.log(r, s, "file.upload", a.Name, wire.CleanRel(q.Get("path")))
	return reply(w, nil)
}

func (p *Panel) handleFileDownload(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	name := r.URL.Query().Get("path")
	return p.download(w, r, path.Base(wire.CleanRel(name)), func(at int64) (c wire.FileChunk, err error) {
		err = p.quick(r.Context(), a.ServerID, wire.OpFileRead, wire.FileRead{App: a.Name, Path: name, Offset: at, Limit: filePiece}, &c)
		return
	}, func() { p.log(r, s, "file.download", a.Name, wire.CleanRel(name)) })
}

// download passes a file on, piece by piece. started runs once the first one
// has come.
func (p *Panel) download(w http.ResponseWriter, r *http.Request, name string, read func(at int64) (wire.FileChunk, error), started func()) error {
	c, err := read(0)
	if err != nil {
		return err
	}
	started()
	attachment(w, name)
	w.Header().Set("Content-Length", strconv.FormatInt(c.Size, 10))
	rc := http.NewResponseController(w)
	size, sent := c.Size, int64(0)
	for {
		_ = rc.SetWriteDeadline(time.Now().Add(time.Minute))
		if int64(len(c.Data)) > size-sent { // a growing log; stop where we said we would
			c.Data = c.Data[:size-sent]
		}
		if _, err := w.Write(c.Data); err != nil {
			return nil
		}
		sent += int64(len(c.Data))
		if sent >= size || len(c.Data) == 0 {
			return nil
		}
		if c, err = read(sent); err != nil {
			p.Log.Warn("download cut off", "name", name, "err", err)
			panic(http.ErrAbortHandler) // so the browser knows it is incomplete
		}
	}
}

func (p *Panel) handleMkdir(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ Path string }](r)
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileMkdir, wire.FileRef{App: a.Name, Path: in.Path}, nil); err != nil {
		return err
	}
	p.log(r, s, "file.mkdir", a.Name, wire.CleanRel(in.Path))
	return reply(w, nil)
}

func (p *Panel) handleRename(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ From, To string }](r)
	if err != nil {
		return err
	}
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileRename, wire.FileRename{App: a.Name, From: in.From, To: in.To}, nil); err != nil {
		return err
	}
	p.log(r, s, "file.rename", a.Name, wire.CleanRel(in.From)+" to "+wire.CleanRel(in.To))
	return reply(w, nil)
}

func (p *Panel) handleSearch(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	st := newSSE(w)
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	err = p.call(ctx, a.ServerID, wire.OpFileSearch, wire.FileSearch{App: a.Name, Query: r.URL.Query().Get("q")}, nil,
		func(b json.RawMessage) { st.sendRaw("hit", b) })
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	st.send("end", msg)
	return nil
}

func (p *Panel) handleTrash(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	var out []wire.Trashed
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileTrashed, wire.AppRef{App: a.Name}, &out); err != nil {
		return err
	}
	return reply(w, out)
}

func (p *Panel) handleTrashRestore(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ ID string }](r)
	if err != nil {
		return err
	}
	var t wire.Trashed
	if err := p.quick(r.Context(), a.ServerID, wire.OpFileRestore, wire.FileRestore{App: a.Name, ID: in.ID}, &t); err != nil {
		return err
	}
	p.log(r, s, "file.restore", a.Name, t.Path)
	return reply(w, t)
}

func attachment(w http.ResponseWriter, name string) {
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	h.Set("Cache-Control", "no-store")
}

// streamFile passes on a download that a server makes as it goes.
func (p *Panel) streamFile(w http.ResponseWriter, r *http.Request, name, server, op string, in any) error {
	rc := http.NewResponseController(w)
	started := false
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	err := p.call(ctx, server, op, in, nil, func(b json.RawMessage) {
		var piece wire.Bytes
		if json.Unmarshal(b, &piece) != nil {
			return
		}
		if !started {
			attachment(w, name)
			started = true
		}
		_ = rc.SetWriteDeadline(time.Now().Add(time.Minute))
		if _, err := w.Write(piece.Data); err != nil {
			cancel()
		}
	})
	switch {
	case err == nil && !started:
		attachment(w, name)
	case err != nil && started:
		p.Log.Warn("download cut off", "name", name, "err", err)
		panic(http.ErrAbortHandler) // so the browser knows it is incomplete
	}
	return err
}

func (p *Panel) handleFileZip(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	dir := wire.CleanRel(r.URL.Query().Get("path"))
	name := path.Base(dir)
	if dir == "." {
		name = a.Name
	}
	p.log(r, s, "file.download", a.Name, dir+" as a zip")
	return p.streamFile(w, r, name+".zip", a.ServerID, wire.OpFileZip, wire.FileRef{App: a.Name, Path: dir})
}

func (p *Panel) handleFileUnzip(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ Path string }](r)
	if err != nil {
		return err
	}
	var to string
	if err := p.within(r.Context(), 100*time.Second, a.ServerID, wire.OpFileUnzip, wire.FileRef{App: a.Name, Path: in.Path}, &to); err != nil {
		return err
	}
	p.log(r, s, "file.unzip", a.Name, wire.CleanRel(in.Path))
	return reply(w, map[string]string{"path": to})
}

const maxImage = 8 << 20

// handleFileImage shows a picture. Only real pictures get through, judged by
// their content, and SVG doesn't count because it can hold scripts.
func (p *Panel) handleFileImage(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	req := wire.FileRead{App: a.Name, Path: r.URL.Query().Get("path"), Limit: filePiece}
	var b []byte
	for {
		var c wire.FileChunk
		if err := p.quick(r.Context(), a.ServerID, wire.OpFileRead, req, &c); err != nil {
			return err
		}
		if c.Size > maxImage {
			return userErr(http.StatusConflict, "Pictures up to 8 MB are shown here. Download bigger ones.")
		}
		b = append(b, c.Data...)
		if int64(len(b)) >= c.Size || len(c.Data) == 0 {
			break
		}
		req.Offset = int64(len(b))
	}
	kind := http.DetectContentType(b)
	if !slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/x-icon"}, kind) {
		return userErr(400, "That isn't a picture the panel can show.")
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
	return nil
}
