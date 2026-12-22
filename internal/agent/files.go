package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const (
	maxChunk    = 1 << 20
	maxUpload   = 10 << 30
	maxListed   = 2000
	maxSearch   = 2 << 20
	maxHits     = 200
	trashFolder = ".trash"
)

// appFiles is one app's folder. All access goes through os.Root, so no path or
// symlink can lead outside it, even one that changes while we look.
type appFiles struct {
	*os.Root
	app string
}

func (a *Agent) openApp(app string) (*appFiles, error) {
	if !wire.ValidName(app) {
		return nil, errors.New("bad app name")
	}
	if _, err := os.Stat(filepath.Join(a.stateDir(app), "state.json")); err != nil {
		return nil, fmt.Errorf("%s isn't set up on this server", app)
	}
	r, err := os.OpenRoot(a.appDir(app))
	if err != nil {
		return nil, err
	}
	return &appFiles{r, app}, nil
}

func (f *appFiles) clean(p string) (string, error) {
	p = wire.CleanRel(p)
	if strings.ContainsRune(p, 0) || p == trashFolder || strings.HasPrefix(p, trashFolder+"/") {
		return "", fs.ErrNotExist
	}
	return p, nil
}

func secretName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.") && name != ".env.example" && name != ".env.sample"
}

// secret also looks at where links lead, so a link can't unmask a file.
func (f *appFiles) secret(p string) bool {
	if secretName(path.Base(p)) {
		return true
	}
	real, err := filepath.EvalSymlinks(filepath.Join(f.Name(), p))
	return err == nil && secretName(filepath.Base(real))
}

// writable: a deploy replaces release folders, so only shared/ can be changed.
func (f *appFiles) writable(p string) bool {
	return (p == "shared" || strings.HasPrefix(p, "shared/")) && !f.secret(p)
}

func (f *appFiles) mustWrite(p string) (string, error) {
	p, err := f.clean(p)
	if err != nil {
		return "", err
	}
	if p == "shared" || !f.writable(p) {
		return "", errors.New("only files inside shared/ can be changed here; change code in Git and env vars in the Env tab")
	}
	return p, nil
}

func (f *appFiles) list(p string) (*wire.FileList, error) {
	p, err := f.clean(p)
	if err != nil {
		return nil, err
	}
	d, err := f.Open(p)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	es, err := d.ReadDir(maxListed + 1)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out := &wire.FileList{Path: p, Writable: f.writable(p), Entries: []wire.FileEntry{}}
	if len(es) > maxListed {
		es, out.More = es[:maxListed], true
	}
	for _, e := range es {
		if p == "." && (e.Name() == trashFolder || e.Name() == "slots") {
			continue
		}
		in, err := e.Info()
		if err != nil {
			continue
		}
		fe := wire.FileEntry{Name: e.Name(), Dir: in.IsDir(), Size: in.Size(), Modified: in.ModTime().UTC(), Mode: fmt.Sprintf("%03o", in.Mode().Perm())}
		if in.Mode()&fs.ModeSymlink != 0 {
			full := path.Join(p, e.Name())
			fe.Link, _ = f.Readlink(full)
			if t, err := f.Stat(full); err == nil {
				fe.Dir, fe.Size = t.IsDir(), t.Size()
			}
		}
		out.Entries = append(out.Entries, fe)
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		return a.Name < b.Name
	})
	return out, nil
}

// openRegular refuses pipes and devices, which could block for ever.
func (f *appFiles) openRegular(p string) (*os.File, fs.FileInfo, error) {
	h, err := f.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	in, err := h.Stat()
	if err == nil && !in.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		h.Close()
		return nil, nil, err
	}
	return h, in, nil
}

func (f *appFiles) read(r wire.FileRead) (*wire.FileChunk, error) {
	p, err := f.clean(r.Path)
	if err != nil {
		return nil, err
	}
	h, in, err := f.openRegular(p)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	out := &wire.FileChunk{Size: in.Size(), Mode: fmt.Sprintf("%03o", in.Mode().Perm()), Writable: f.writable(p)}
	if f.secret(p) {
		b, err := io.ReadAll(io.LimitReader(h, maxChunk))
		if err != nil {
			return nil, err
		}
		out.Data, out.Masked = maskEnv(b), true
		out.Size = int64(len(out.Data))
		if r.Offset >= out.Size {
			out.Data = nil
		}
		return out, nil
	}
	if r.Limit <= 0 || r.Limit > maxChunk {
		r.Limit = maxChunk
	}
	if r.Offset < 0 {
		r.Offset = max(0, in.Size()+r.Offset)
	}
	out.Offset = r.Offset
	buf := make([]byte, r.Limit)
	n, err := h.ReadAt(buf, r.Offset)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out.Data = buf[:n]
	if r.Offset == 0 && int64(n) == in.Size() {
		out.Sum = sum(out.Data)
	}
	return out, nil
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var envLine = regexp.MustCompile(`^\s*#?\s*(export\s+)?[A-Za-z_][A-Za-z0-9_.]*\s*=`)

// maskEnv keeps names and hides everything that could be a value, including
// commented-out ones and the later lines of multi-line values.
func maskEnv(b []byte) []byte {
	var out bytes.Buffer
	for l := range strings.Lines(string(b)) {
		l = strings.TrimRight(l, "\r\n")
		t := strings.TrimSpace(l)
		switch {
		case envLine.MatchString(l):
			k, _, _ := strings.Cut(l, "=")
			out.WriteString(k + "=••••••••")
		case t == "" || strings.HasPrefix(t, "#"):
			out.WriteString(l)
		default:
			out.WriteString("••••••••")
		}
		out.WriteByte('\n')
	}
	return out.Bytes()
}

var uploadID = regexp.MustCompile(`^[a-f0-9]{16,64}$`)

func (f *appFiles) write(w wire.FileWrite) (*wire.FileChunk, error) {
	p, err := f.mustWrite(w.Path)
	if err != nil {
		return nil, err
	}
	if !uploadID.MatchString(w.Upload) || w.Offset < 0 || len(w.Data) > maxChunk {
		return nil, errors.New("bad upload")
	}
	if w.Offset+int64(len(w.Data)) > maxUpload {
		return nil, errors.New("files can be up to 10 GB")
	}
	uid, gid, err := ids(f.app)
	if err != nil {
		return nil, err
	}
	// Small files always go through: they may be the fix.
	if free, err := diskFree(f.Name()); w.Offset > 0 && err == nil && free < 512<<20 {
		return nil, errors.New("the server's disk is almost full")
	}
	part := trashFolder + "/upload-" + w.Upload
	flags := os.O_WRONLY
	if w.Offset == 0 {
		f.Remove(part) // left by a try that was cut off
		flags |= os.O_CREATE | os.O_EXCL
	}
	h, err := f.OpenFile(part, flags, 0o600)
	if err != nil {
		return nil, err
	}
	in, err := h.Stat()
	if err == nil && in.Size() < w.Offset {
		err = errors.New("upload pieces arrived out of order")
	}
	if err == nil && in.Size() > w.Offset { // this piece is sent a second time
		err = h.Truncate(w.Offset)
	}
	if err == nil {
		_, err = h.WriteAt(w.Data, w.Offset)
	}
	if err = errors.Join(err, h.Close()); err != nil {
		f.Remove(part)
		return nil, err
	}
	if !w.Final {
		return nil, nil
	}
	ok := false
	defer func() {
		if !ok {
			f.Remove(part)
		}
	}()
	mode := fs.FileMode(0o640)
	if old, err := f.Lstat(p); err == nil {
		switch {
		case w.NewOnly:
			return nil, errors.New("there is already something with that name")
		case !old.Mode().IsRegular():
			return nil, errors.New("not a regular file")
		}
		if w.IfSum != "" {
			b, err := f.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if sum(b) != w.IfSum {
				return nil, errors.New("this file changed on the server after you opened it; reload it and make your edit again")
			}
		}
		mode = old.Mode().Perm()
		if _, err := f.toTrash(p, "replaced"); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := errors.Join(f.Chmod(part, mode), f.Lchown(part, uid, gid)); err != nil {
		return nil, err
	}
	if err := f.Rename(part, p); err != nil {
		return nil, err
	}
	ok = true
	return &wire.FileChunk{Size: w.Offset + int64(len(w.Data)), Mode: fmt.Sprintf("%03o", mode), Writable: true}, nil
}

func (f *appFiles) mkdir(p string) error {
	p, err := f.mustWrite(p)
	if err != nil {
		return err
	}
	uid, gid, err := ids(f.app)
	if err != nil {
		return err
	}
	if err := f.Mkdir(p, 0o750); err != nil {
		return err
	}
	return f.Lchown(p, uid, gid)
}

func (f *appFiles) rename(r wire.FileRename) error {
	from, err := f.mustWrite(r.From)
	if err != nil {
		return err
	}
	to, err := f.mustWrite(r.To)
	if err != nil {
		return err
	}
	if _, err := f.Lstat(to); err == nil {
		return errors.New("there is already something with that name")
	}
	return f.Root.Rename(from, to)
}

// toTrash moves a file or folder aside; the caller has checked the path.
func (f *appFiles) toTrash(p, why string) (*wire.Trashed, error) {
	in, err := f.Lstat(p)
	if err != nil {
		return nil, err
	}
	rnd := make([]byte, 6)
	_, _ = rand.Read(rnd)
	now := time.Now().UTC()
	t := &wire.Trashed{ID: now.Format("20060102150405") + "-" + hex.EncodeToString(rnd), Path: p, Why: why,
		Dir: in.IsDir(), Size: in.Size(), At: now, PurgeAt: now.AddDate(0, 0, wire.TrashDays)}
	dir := trashFolder + "/" + t.ID
	if err := f.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	meta, _ := json.Marshal(t)
	if err := f.WriteFile(dir+"/meta.json", meta, 0o600); err != nil {
		return nil, err
	}
	if err := f.Root.Rename(p, dir+"/item"); err != nil {
		_ = f.RemoveAll(dir)
		return nil, err
	}
	return t, nil
}

func (f *appFiles) trashed() ([]wire.Trashed, error) {
	d, err := f.Open(trashFolder)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	es, err := d.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := []wire.Trashed{}
	for _, e := range es {
		var t wire.Trashed
		if b, err := f.ReadFile(trashFolder + "/" + e.Name() + "/meta.json"); err == nil && json.Unmarshal(b, &t) == nil {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, nil
}

var trashID = regexp.MustCompile(`^[0-9]{14}-[a-f0-9]{12}$`)

func (f *appFiles) restore(id string) (*wire.Trashed, error) {
	if !trashID.MatchString(id) {
		return nil, errors.New("bad trash id")
	}
	dir := trashFolder + "/" + id
	b, err := f.ReadFile(dir + "/meta.json")
	if err != nil {
		return nil, errors.New("that isn't in the trash any more")
	}
	var t wire.Trashed
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	p, err := f.mustWrite(t.Path)
	if err != nil {
		return nil, err
	}
	if _, err := f.Lstat(p); err == nil {
		if t.Why != "replaced" {
			return nil, fmt.Errorf("%s exists again; rename it first", p)
		}
		if _, err := f.toTrash(p, "replaced"); err != nil {
			return nil, err
		}
	}
	if err := f.Root.Rename(dir+"/item", p); err != nil {
		return nil, err
	}
	return &t, f.RemoveAll(dir)
}

func (f *appFiles) purge(limit time.Time) {
	d, err := f.Open(trashFolder)
	if err != nil {
		return
	}
	es, _ := d.ReadDir(-1)
	d.Close()
	for _, e := range es {
		in, err := e.Info()
		if err != nil {
			continue
		}
		at := in.ModTime()
		if s, _, ok := strings.Cut(e.Name(), "-"); ok && trashID.MatchString(e.Name()) {
			at, _ = time.Parse("20060102150405", s)
		}
		if at.Before(limit) {
			_ = f.RemoveAll(trashFolder + "/" + e.Name())
		}
	}
}

// search looks at names and contents in the live release and shared/.
func (f *appFiles) search(ctx context.Context, q string, emit func(any) error) error {
	q = strings.ToLower(strings.TrimSpace(q))
	if len(q) < 2 {
		return errors.New("type at least two characters")
	}
	hits := 0
	hit := func(h wire.FileHit) error {
		hits++
		if err := emit(h); err != nil {
			return err
		}
		if hits >= maxHits {
			return fs.SkipAll
		}
		return nil
	}
	roots := [][2]string{{"shared", "shared"}}
	if live, err := f.Readlink("current"); err == nil {
		roots = append([][2]string{{live, "current"}}, roots...)
	}
	for _, r := range roots {
		err := fs.WalkDir(f.FS(), r[0], func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return nil // unreadable or just deleted
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == ".npm" || d.Name() == ".cache") {
				return fs.SkipDir
			}
			shown := r[1] + strings.TrimPrefix(p, r[0])
			if p != r[0] && strings.Contains(strings.ToLower(d.Name()), q) {
				if err := hit(wire.FileHit{Path: shown}); err != nil {
					return err
				}
			}
			if !d.Type().IsRegular() || secretName(d.Name()) {
				return nil
			}
			if in, err := d.Info(); err != nil || in.Size() > maxSearch {
				return nil
			}
			h, _, err := f.openRegular(p)
			if err != nil {
				return nil
			}
			defer h.Close()
			sc := bufio.NewScanner(h)
			sc.Buffer(make([]byte, 64<<10), maxSearch)
			for n, inFile := 1, 0; sc.Scan() && inFile < 5; n++ {
				if bytes.IndexByte(sc.Bytes(), 0) >= 0 {
					return nil // binary
				}
				t := sc.Text()
				i := strings.Index(strings.ToLower(t), q)
				if i < 0 {
					continue
				}
				inFile++
				from := max(0, min(i, len(t))-60)
				t = strings.TrimSpace(strings.ToValidUTF8(t[from:min(len(t), from+200)], ""))
				if err := hit(wire.FileHit{Path: shown, Line: n, Text: t}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if hits >= maxHits {
			break
		}
	}
	return nil
}
