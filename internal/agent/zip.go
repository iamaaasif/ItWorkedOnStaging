package agent

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"
)

const (
	maxUnzip      = 4 << 30
	maxUnzipFiles = 100_000
)

// zip streams a folder. Env files are left out, as their values are hidden in
// the file viewer too, and so are links.
func (f *appFiles) zip(ctx context.Context, p string, w io.Writer) error {
	p, err := f.clean(p)
	if err != nil {
		return err
	}
	if p == "current" || strings.HasPrefix(p, "current/") {
		live, err := f.Readlink("current")
		if err != nil {
			return err
		}
		p = live + strings.TrimPrefix(p, "current")
	}
	z := zip.NewWriter(w)
	err = fs.WalkDir(f.FS(), p, func(name string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if name == trashFolder || name == "slots" {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() || f.secret(name) {
			return nil
		}
		h, in, err := f.openRegular(name)
		if err != nil {
			return nil // just deleted
		}
		defer h.Close()
		rel := strings.TrimPrefix(strings.TrimPrefix(name, p), "/")
		if p == "." {
			rel = name
		}
		if rel == "" {
			return errors.New("that isn't a folder")
		}
		e, err := z.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Deflate, Modified: in.ModTime()})
		if err != nil {
			return err
		}
		_, err = io.Copy(e, h)
		return err
	})
	return errors.Join(err, z.Close())
}

// unzip unpacks an archive into a new folder next to it.
func (f *appFiles) unzip(ctx context.Context, p string) (string, error) {
	p, err := f.mustWrite(p)
	if err != nil {
		return "", err
	}
	h, in, err := f.openRegular(p)
	if err != nil {
		return "", err
	}
	defer h.Close()
	z, err := zip.NewReader(h, in.Size())
	if err != nil {
		return "", errors.New("that isn't a zip file")
	}
	if len(z.File) > maxUnzipFiles {
		return "", errors.New("that zip has more than 100,000 files in it")
	}
	uid, gid, err := ids(f.app)
	if err != nil {
		return "", err
	}
	dir := path.Join(path.Dir(p), cleanName(p))
	if err := f.Mkdir(dir, 0o750); err != nil {
		return "", errors.New("there is already something called " + path.Base(dir) + " here")
	}
	undo := func(err error) (string, error) { _ = f.RemoveAll(dir); return "", err }
	if err := f.Lchown(dir, uid, gid); err != nil {
		return undo(err)
	}
	made := map[string]bool{dir: true}
	var mkdirs func(string) error
	mkdirs = func(d string) error {
		if made[d] {
			return nil
		}
		if err := mkdirs(path.Dir(d)); err != nil {
			return err
		}
		if err := f.Mkdir(d, 0o750); err != nil {
			return err
		}
		made[d] = true
		return f.Lchown(d, uid, gid)
	}
	left := int64(maxUnzip)
	for _, e := range z.File {
		if ctx.Err() != nil {
			return undo(ctx.Err())
		}
		name := strings.TrimSuffix(e.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00") {
			return undo(errors.New("the zip has a file with an unsafe name in it"))
		}
		to := path.Join(dir, name)
		if e.FileInfo().IsDir() {
			if err := mkdirs(to); err != nil {
				return undo(err)
			}
			continue
		}
		if !e.Mode().IsRegular() { // links
			continue
		}
		if err := mkdirs(path.Dir(to)); err != nil {
			return undo(err)
		}
		if err := func() error {
			src, err := e.Open()
			if err != nil {
				return err
			}
			defer src.Close()
			out, err := f.Create(to)
			if err != nil {
				return err
			}
			n, err := io.Copy(out, io.LimitReader(src, left+1))
			if left -= n; left < 0 {
				err = errors.New("the zip unpacks to more than 4 GB")
			}
			return errors.Join(err, out.Chmod(0o640), out.Chown(uid, gid), out.Close())
		}(); err != nil {
			return undo(err)
		}
	}
	return dir, nil
}
