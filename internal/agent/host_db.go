package agent

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Databases that run on the server itself, whoever installed them. The agent
// is root there, which most of them take as their administrator over the
// socket file: PostgreSQL from its own user, MariaDB and MySQL from root.

func hostDBs(ctx context.Context, r wire.DockerDBList) ([]wire.DockerDBServer, error) {
	return listDBs(ctx, hostPlaces(ctx), r.Logins), nil
}

// hostPlaces finds them by their socket files, and MongoDB by its port. One
// that isn't running isn't there.
func hostPlaces(ctx context.Context) []*dbPlace {
	out := []*dbPlace{}
	seen := map[string]bool{}
	add := func(engine, path, service string, d *insideDialer) {
		if seen[path] {
			return
		}
		seen[path] = true
		out = append(out, &dbPlace{name: engine + ":" + path, service: service, engine: engine, ways: []dbWay{{d: d}}})
	}
	for _, p := range listening() {
		in, err := os.Lstat(p) // one of a container on the server's network isn't in its files
		if err != nil || in.Mode().Type() != os.ModeSocket || !databaseUser(in) {
			continue
		}
		d := &insideDialer{pid: 1, paths: []string{p}}
		base := filepath.Base(p)
		if port, ok := strings.CutPrefix(base, ".s.PGSQL."); ok && !seen["pg"+port] {
			seen["pg"+port] = true
			d.tcp = "127.0.0.1:" + port
			add("pg", p, "PostgreSQL on port "+port, d)
		} else if base == "mysqld.sock" || base == "mysql.sock" || base == "mariadb.sock" {
			add("mysql", p, "MariaDB or MySQL", d)
		}
	}
	for _, l := range listeners(ctx) {
		if l.prog != "mongod" && l.prog != "mongos" || l.pid <= 0 {
			continue
		}
		in, err := os.Stat("/proc/" + strconv.Itoa(l.pid))
		if err != nil || !databaseUser(in) {
			continue
		}
		port := strconv.Itoa(l.port)
		add("mongo", port, "MongoDB on port "+port, &insideDialer{pid: l.pid, paths: []string{"/tmp/mongodb-" + port + ".sock", "/run/mongodb/mongodb-" + port + ".sock"}, tcp: "127.0.0.1:" + port})
	}
	return out
}

// listening are the socket files that something on the server answers on.
func listening() []string {
	var out []string
	for l := range strings.Lines(readFile("/proc/net/unix")) {
		// Num RefCount Protocol Flags Type St Inode Path; the flag is for listening.
		if f := strings.Fields(l); len(f) == 8 && f[3] == "00010000" && filepath.IsAbs(f[7]) && !slices.Contains(out, f[7]) {
			out = append(out, f[7])
		}
	}
	slices.Sort(out)
	return out
}

// databaseUser reports whether something belongs to the system or to a
// database, and not to a person. Anybody can put a socket in /tmp, and logins
// must not go to one of theirs.
func databaseUser(in os.FileInfo) bool {
	uid, ok := uidOf(in)
	if !ok || uid < 1000 {
		return ok
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	return err == nil && slices.Contains([]string{"postgres", "mysql", "mariadb", "mongodb", "mongod"}, u.Username)
}

func uidOf(in os.FileInfo) (int, bool) {
	s, ok := in.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(s.Uid), true
}

// outside fills in how to log in to a database without Docker: with the login
// that was entered for it, or the way its administrator does on the server.
func (p *dbPlace) outside(own *wire.DBLogin) {
	d := p.ways[0].d
	p.ways = nil
	way := func(d *insideDialer, l wire.DBLogin) { // each with a count of its own
		p.ways = append(p.ways, dbWay{d, l})
	}
	switch {
	case own != nil && p.engine == "pg": // passwords are often only asked for over the port
		way(&insideDialer{tcp: d.tcp}, *own)
		way(&insideDialer{pid: 1, paths: d.paths}, *own)
	case own != nil:
		way(&insideDialer{pid: d.pid, paths: d.paths, tcp: d.tcp}, *own)
	case p.engine == "pg": // the default setup lets in whoever has the same name on the server
		if in, err := os.Stat(d.paths[0]); err == nil {
			uid, _ := uidOf(in)
			if u, err := user.LookupId(strconv.Itoa(uid)); err == nil && uid != 0 {
				way(&insideDialer{paths: d.paths, as: uid}, wire.DBLogin{User: u.Username})
			}
		}
	case p.engine == "mysql":
		way(&insideDialer{pid: 1, paths: d.paths}, wire.DBLogin{User: "root"})
		for _, l := range mysqlAdmins() {
			way(&insideDialer{pid: 1, paths: d.paths}, l)
		}
	default:
		way(&insideDialer{pid: d.pid, paths: d.paths, tcp: d.tcp}, wire.DBLogin{})
	}
}

// mysqlAdmins are the logins that Ubuntu, CyberPanel and people keep on the
// server for root.
func mysqlAdmins() []wire.DBLogin {
	var out []wire.DBLogin
	for _, f := range []string{"/root/.my.cnf", "/etc/mysql/debian.cnf"} {
		l, in := wire.DBLogin{User: "root"}, false
		for s := bufio.NewScanner(strings.NewReader(readFile(f))); s.Scan(); {
			line := strings.TrimSpace(s.Text())
			if strings.HasPrefix(line, "[") {
				if in && l.Password != "" { // the first part that has one
					break
				}
				in = line == "[client]" || line == "[mysql]"
				continue
			}
			k, v, _ := strings.Cut(line, "=")
			v = strings.TrimSpace(v)
			if len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				v = v[1 : len(v)-1]
			}
			switch strings.TrimSpace(k) {
			case "user":
				if in {
					l.User = v
				}
			case "password":
				if in {
					l.Password = v
				}
			}
		}
		if l.Password != "" {
			out = append(out, l)
		}
	}
	if pw := strings.TrimSpace(readFile("/etc/cyberpanel/mysqlPassword")); pw != "" && !strings.ContainsAny(pw, "{\n") { // JSON when its database is elsewhere
		out = append(out, wire.DBLogin{User: "root", Password: pw})
	}
	return out
}

// dialAs connects to a socket file as another user of the server, which is who
// the other side then sees. Only this thread changes, and only for the moment
// of connecting.
func dialAs(path string, uid int) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &unix.Timeval{Sec: 5}); err != nil {
		return nil, err
	}
	const same = ^uintptr(0)
	runtime.LockOSThread()
	if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, same, uintptr(uid), same); e != 0 {
		runtime.UnlockOSThread()
		return nil, e
	}
	err = unix.Connect(fd, &unix.SockaddrUnix{Name: path})
	if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, same, uintptr(os.Getuid()), same); e != 0 {
		// Nothing else may run on this thread, so it stays locked and ends
		// with this goroutine.
		return nil, errors.New("can't become root again: " + e.Error())
	}
	runtime.UnlockOSThread()
	if err != nil {
		return nil, err
	}
	return net.FileConn(f)
}
