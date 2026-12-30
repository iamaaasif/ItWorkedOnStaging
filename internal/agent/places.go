package agent

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// This reads any file of the server or of a running container, for the file
// browser. It never writes, and never runs anything in a container: a
// container's files are read through /proc/<pid>/root, where links lead to
// what the container itself would see.
//
// Some things stay closed to everyone: the panel's and the agent's own data,
// because it is the key to all servers, password hashes, private keys, and
// what isn't a file at all, such as /proc and /dev.

// place is an open root folder.
type place struct {
	root   int
	sealed []inode
}

type inode struct{ dev, ino uint64 }

// sealedPaths are looked up on the server for each request, so they are
// recognised by what they are, whichever way a path or a container leads there.
var sealedPaths = []string{
	"/var/lib/iwos-agent", "/var/lib/iwos-panel", "/var/backups/iwos-panel", "/etc/iwos-panel", "/etc/default/iwos-panel", "/etc/iwos-mail",
	"/etc/shadow", "/etc/shadow-", "/etc/gshadow", "/etc/gshadow-", "/var/backups/shadow.bak", "/var/backups/gshadow.bak", "/var/lib/iwos-agent/agent.key", "/var/lib/iwos-agent/cyberpanel.json",
	"/var/lib/iwos-panel/panel.db", "/var/lib/iwos-panel/master.key",
}

// These file systems aren't files on a disk. Reading some of them blocks, or
// changes something.
var pseudo = []int64{
	unix.PROC_SUPER_MAGIC, unix.SYSFS_MAGIC, unix.CGROUP_SUPER_MAGIC, unix.CGROUP2_SUPER_MAGIC, unix.DEBUGFS_MAGIC, unix.TRACEFS_MAGIC,
	unix.SECURITYFS_MAGIC, unix.BPF_FS_MAGIC, unix.PSTOREFS_MAGIC, unix.EFIVARFS_MAGIC, unix.DEVPTS_SUPER_MAGIC, unix.HUGETLBFS_MAGIC,
	unix.SELINUX_MAGIC, unix.SMACK_MAGIC, unix.NSFS_MAGIC, unix.BINFMTFS_MAGIC, 0x62656570 /* configfs */, 0x65735543 /* fusectl */, 0x19800202, /* mqueue */
}

var (
	errSealed = errors.New("this isn't shown: it holds keys or password hashes, or belongs to the panel itself")
	errPseudo = errors.New("this isn't a real file or folder, but a view into the running system")
	errNoFile = errors.New("only files and folders can be opened")
)

func (a *Agent) openPlace(ctx context.Context, r wire.Place) (*place, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	root := "/"
	if r.Container != "" {
		l, err := containers(ctx, r.Project)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(l, func(c container) bool { return c.name() == r.Container && c.Labels[projectKey] == r.Project })
		if i < 0 {
			return nil, errors.New("that container isn't there any more")
		}
		var c inspected
		if err := dockerAPI(ctx, "GET", "/containers/"+l[i].ID+"/json", &c); err != nil {
			return nil, err
		}
		if c.State.Pid <= 0 {
			return nil, errors.New("this container isn't running, so its files can't be looked at")
		}
		root = fmt.Sprintf("/proc/%d/root", c.State.Pid)
	}
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("this container isn't running, so its files can't be looked at")
	}
	p := &place{root: fd}
	seal := append([]string{a.StateDir}, sealedPaths...)
	// The panel may run here too, with its data or its key somewhere else.
	if b, err := os.ReadFile("/etc/default/iwos-panel"); err == nil {
		for l := range strings.Lines(string(b)) {
			k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
			if v = strings.Trim(v, `"'`); (k == "IWOS_DATA" || k == "IWOS_MASTER_KEY_FILE") && path.IsAbs(v) && path.Clean(v) != "/" {
				seal = append(seal, v)
			}
		}
	}
	for _, s := range seal {
		var st unix.Stat_t
		if unix.Stat(s, &st) == nil {
			p.sealed = append(p.sealed, inode{st.Dev, st.Ino})
		}
	}
	if r.Container != "" {
		p.sealHashes()
	}
	return p, nil
}

// sealHashes closes the password hashes that a container has of its own.
func (p *place) sealHashes() {
	for _, s := range []string{"/etc/shadow", "/etc/shadow-", "/etc/gshadow", "/etc/gshadow-"} {
		fd, err := unix.Openat2(p.root, s, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
		if err != nil {
			continue
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) == nil {
			p.sealed = append(p.sealed, inode{st.Dev, st.Ino})
		}
		unix.Close(fd)
	}
}

func (a *Agent) inPlace(ctx context.Context, r wire.Place, do func(*place) (any, error)) (any, error) {
	p, err := a.openPlace(ctx, r)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	return do(p)
}

func (p *place) Close() { unix.Close(p.root) }

func (p *place) isSealed(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) != nil || slices.Contains(p.sealed, inode{st.Dev, st.Ino})
}

// inSealed walks up from a folder to the root.
func (p *place) inSealed(dir int) bool {
	at, err := unix.Dup(dir)
	if err != nil {
		return true
	}
	defer func() { unix.Close(at) }()
	var last unix.Stat_t
	for range 256 {
		if p.isSealed(at) {
			return true
		}
		var st unix.Stat_t
		if unix.Fstat(at, &st) != nil {
			return true
		}
		if st.Dev == last.Dev && st.Ino == last.Ino { // .. of the root is the root
			return false
		}
		last = st
		up, err := unix.Openat(at, "..", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return true
		}
		unix.Close(at)
		at = up
	}
	return true
}

func isPseudo(fd int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) != nil || slices.Contains(pseudo, int64(st.Type))
}

func (p *place) dir(name string) (int, error) {
	return unix.Openat2(p.root, name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
}

// folder opens one and checks it.
func (p *place) folder(name string) (*os.File, error) {
	fd, err := p.dir("/" + wire.CleanRel(name))
	if err != nil {
		return nil, plainErr(err)
	}
	switch {
	case isPseudo(fd):
		err = errPseudo
	case p.inSealed(fd):
		err = errSealed
	}
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// file opens a regular one. It follows links itself, one at a time, so that
// it knows the folder that the file really lies in.
func (p *place) file(name string) (*os.File, fs.FileInfo, error) {
	at := "/" + wire.CleanRel(name)
	for range 40 {
		i := strings.LastIndexByte(at, '/')
		dir, base := at[:i+1], at[i+1:]
		if base == "" || base == "." || base == ".." {
			return nil, nil, errNoFile
		}
		d, err := p.dir(dir)
		if err != nil {
			return nil, nil, plainErr(err)
		}
		buf := make([]byte, 4096)
		if n, err := unix.Readlinkat(d, base, buf); err == nil {
			unix.Close(d)
			if at = string(buf[:n]); !strings.HasPrefix(at, "/") {
				at = dir + at
			}
			continue
		}
		h, in, err := p.fileIn(d, base, true)
		unix.Close(d)
		return h, in, err
	}
	return nil, nil, errors.New("this link leads in circles")
}

// fileIn opens a file of an open folder, without following a link.
func (p *place) fileIn(dir int, base string, checkDir bool) (*os.File, fs.FileInfo, error) {
	if checkDir && p.inSealed(dir) {
		return nil, nil, errSealed
	}
	// O_NONBLOCK, because opening a pipe would wait for its other end. A device
	// can do anything when it's opened, so look first.
	var st unix.Stat_t
	if err := unix.Fstatat(dir, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, nil, plainErr(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, nil, errNoFile
	}
	fd, err := unix.Openat(dir, base, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, plainErr(err)
	}
	h := os.NewFile(uintptr(fd), base)
	in, err := h.Stat()
	switch {
	case err != nil:
	case !in.Mode().IsRegular():
		err = errNoFile
	case isPseudo(fd):
		err = errPseudo
	case p.isSealed(fd) || privateKey(h):
		err = errSealed
	}
	if err != nil {
		h.Close()
		return nil, nil, err
	}
	return h, in, nil
}

// privateKey looks at how a file starts, or for certificate bundles anywhere
// in the first part.
func privateKey(h *os.File) bool {
	b := make([]byte, 16<<10)
	n, _ := h.ReadAt(b, 0)
	b = b[:n]
	for {
		i := bytes.Index(b, []byte("-----BEGIN "))
		if i < 0 {
			return false
		}
		b = b[i+11:]
		if l, _, _ := bytes.Cut(b[:min(len(b), 60)], []byte("\n")); bytes.Contains(l, []byte("PRIVATE KEY")) {
			return true
		}
	}
}

func plainErr(err error) error {
	switch {
	case errors.Is(err, unix.ENOENT):
		return errors.New("that isn't there any more")
	case errors.Is(err, unix.ENOTDIR):
		return errors.New("that isn't a folder")
	case errors.Is(err, unix.ELOOP):
		return errors.New("this link leads in circles")
	}
	return err
}

func (p *place) list(name string) (*wire.FileList, error) {
	d, err := p.folder(name)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	fd := int(d.Fd())
	names, err := d.Readdirnames(maxListed + 1)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out := &wire.FileList{Path: wire.CleanRel(name), Entries: []wire.FileEntry{}}
	if len(names) > maxListed {
		names, out.More = names[:maxListed], true
	}
	for _, n := range names {
		var st unix.Stat_t
		if unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT) != nil {
			continue
		}
		e := wire.FileEntry{Name: strings.ToValidUTF8(n, "�"), Size: st.Size, Modified: time.Unix(st.Mtim.Unix()).UTC(), Mode: fmt.Sprintf("%03o", st.Mode&0o777)}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			e.Dir = true
		case unix.S_IFLNK:
			buf := make([]byte, 1024)
			if n, err := unix.Readlinkat(fd, n, buf); err == nil {
				e.Link = strings.ToValidUTF8(string(buf[:n]), "�")
			}
			if t, err := p.dir("/" + path.Join(wire.CleanRel(name), n)); err == nil {
				e.Dir = true
				unix.Close(t)
			}
		}
		out.Entries = append(out.Entries, e)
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

func (p *place) read(r wire.PlaceRead) (*wire.FileChunk, error) {
	h, in, err := p.file(r.Path)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	if r.Limit <= 0 || r.Limit > maxChunk {
		r.Limit = maxChunk
	}
	if r.Offset < 0 {
		r.Offset = max(0, in.Size()+r.Offset)
	}
	buf := make([]byte, r.Limit)
	n, err := h.ReadAt(buf, r.Offset)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out := &wire.FileChunk{Size: in.Size(), Offset: r.Offset, Mode: fmt.Sprintf("%03o", in.Mode().Perm()), Data: buf[:n]}
	if r.Offset == 0 && int64(n) == in.Size() {
		out.Sum = sum(out.Data)
	}
	return out, nil
}

const maxPlaceFiles = 300_000

// found is what a walk through a folder calls for each thing in it. why is set
// for what can't be read or isn't shown.
type found func(dir int, rel, base string, st *unix.Stat_t, why string) error

// walk goes through a folder without following links.
func (p *place) walk(ctx context.Context, fd int, rel string, depth int, fn found) error {
	if depth > 200 {
		return fn(fd, rel, "", nil, "too deep")
	}
	// A second descriptor, because reading names moves the first one along.
	again, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fn(fd, rel, "", nil, "couldn't be read")
	}
	d := os.NewFile(uintptr(again), rel)
	defer d.Close()
	for {
		names, err := d.Readdirnames(500)
		for _, n := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var st unix.Stat_t
			if unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT) != nil {
				continue // just deleted
			}
			at := path.Join(rel, n)
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				if err := fn(fd, at, n, &st, ""); err != nil {
					return err
				}
				continue
			}
			sub, err := unix.Openat(fd, n, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			switch {
			case isPseudo(sub):
				err = fn(sub, at+"/", "", nil, "a view into the running system")
			case p.isSealed(sub):
				err = fn(sub, at+"/", "", nil, "keys, or the panel's own data")
			default:
				if err = fn(sub, at+"/", "", &st, ""); err == nil {
					err = p.walk(ctx, sub, at, depth+1, fn)
				}
			}
			unix.Close(sub)
			if err != nil {
				return err
			}
		}
		if err != nil || len(names) == 0 {
			return nil
		}
	}
}

func (p *place) size(ctx context.Context, name string) (*wire.PlaceSize, error) {
	d, err := p.folder(name)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	out := &wire.PlaceSize{}
	err = p.walk(ctx, int(d.Fd()), "", 0, func(_ int, _, _ string, st *unix.Stat_t, why string) error {
		if st != nil && why == "" && st.Mode&unix.S_IFMT == unix.S_IFREG {
			out.Files++
			// A file with holes, such as a disk image, would be written out in full.
			out.Bytes += st.Size
		}
		return tooMuch(out)
	})
	return out, err
}

func tooMuch(s *wire.PlaceSize) error {
	if s.Files > maxPlaceFiles || s.Bytes > wire.MaxPlaceZip {
		return errors.New("this folder has more than 10 GB or 300,000 files in it; download the parts that you need")
	}
	return nil
}

// Packing a folder keeps a processor busy, so one at a time.
var packing sync.Mutex

// zip packs a folder as it is sent, so it takes no space on the server. What
// is left out is named in a list at the end.
func (p *place) zip(ctx context.Context, name string, w io.Writer) error {
	if !packing.TryLock() {
		return errors.New("another folder of this server is being downloaded; try again when it's done")
	}
	defer packing.Unlock()
	done := make(chan error, 1)
	go func() {
		// Behind the sites that run here. The thread keeps that rank, so it isn't
		// given back: it ends with this function.
		runtime.LockOSThread()
		_ = unix.Setpriority(unix.PRIO_PROCESS, unix.Gettid(), 15)
		done <- p.pack(ctx, name, w)
	}()
	return <-done
}

func (p *place) pack(ctx context.Context, name string, w io.Writer) error {
	d, err := p.folder(name)
	if err != nil {
		return err
	}
	defer d.Close()
	z := zip.NewWriter(w)
	z.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, flate.BestSpeed) })
	var left []string
	var all wire.PlaceSize
	err = p.walk(ctx, int(d.Fd()), "", 0, func(dir int, rel, base string, st *unix.Stat_t, why string) error {
		skip := func(why string) error {
			if len(left) < 10_000 {
				left = append(left, rel+": "+why)
			}
			return nil
		}
		if why != "" {
			return skip(why)
		}
		h := &zip.FileHeader{Name: strings.ToValidUTF8(rel, "_"), Method: zip.Deflate, Modified: time.Unix(st.Mtim.Unix())}
		perm := fs.FileMode(st.Mode & 0o777)
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			h.Method = zip.Store
			h.SetMode(fs.ModeDir | perm)
			_, err := z.CreateHeader(h)
			return err
		case unix.S_IFLNK:
			buf := make([]byte, 4096)
			n, err := unix.Readlinkat(dir, base, buf)
			if err != nil {
				return nil
			}
			h.Method = zip.Store
			h.SetMode(fs.ModeSymlink | 0o777)
			e, err := z.CreateHeader(h)
			if err == nil {
				_, err = e.Write(buf[:n])
			}
			return err
		case unix.S_IFREG:
		default:
			return skip("not a file")
		}
		f, _, err := p.fileIn(dir, base, false)
		if errors.Is(err, errSealed) {
			return skip("a private key or password hashes")
		}
		if err != nil {
			return skip("couldn't be read")
		}
		defer f.Close()
		h.SetMode(perm)
		if packed(base) {
			h.Method = zip.Store
		}
		e, err := z.CreateHeader(h)
		if err != nil {
			return err
		}
		n, err := io.Copy(e, ctxReader{ctx, io.LimitReader(f, wire.MaxPlaceZip-all.Bytes+1)})
		all.Files++
		all.Bytes += n
		return errors.Join(err, tooMuch(&all))
	})
	if err == nil && len(left) > 0 {
		var e io.Writer
		if e, err = z.Create("NOT IN THIS DOWNLOAD.txt"); err == nil {
			_, err = io.WriteString(e, strings.Join(left, "\n")+"\n")
		}
	}
	return errors.Join(err, z.Close())
}

// packed: packing these again only costs time.
func packed(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".zip", ".gz", ".tgz", ".xz", ".zst", ".bz2", ".7z", ".rar", ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".mp4", ".webm", ".mov", ".mp3", ".woff", ".woff2", ".pdf", ".deb":
		return true
	}
	return false
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}
