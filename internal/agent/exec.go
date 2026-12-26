package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// run executes a fixed program with arguments (never a shell line) and returns
// its output.
func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SYSTEMD_COLORS=0", "SYSTEMD_PAGER=")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), fmt.Errorf("%s: %s", filepath.Base(name), msg)
	}
	return out.String(), nil
}

// stream executes a program and hands over its output line by line.
func stream(ctx context.Context, line func(string), name string, args ...string) error {
	return streamCmd(ctx, line, exec.CommandContext(ctx, name, args...))
}

// streamCmd is stream for a command that needs more setup.
func streamCmd(ctx context.Context, line func(string), cmd *exec.Cmd) error {
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "LC_ALL=C", "SYSTEMD_COLORS=0")
	cmd.WaitDelay = 5 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		eachLine(pr, line)
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// eachLine splits output into lines, cutting ones that are absurdly long.
func eachLine(r io.Reader, fn func(string)) {
	const max = 4000
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	for {
		part, isPrefix, err := br.ReadLine()
		if err != nil {
			if len(buf) > 0 {
				fn(string(buf))
			}
			return
		}
		if len(buf) < max {
			buf = append(buf, part...)
		}
		if isPrefix {
			continue
		}
		if len(buf) > max {
			buf = append(buf[:max], "…"...)
		}
		// Progress bars redraw with \r; only the final state matters.
		if i := bytes.LastIndexByte(buf, '\r'); i >= 0 {
			buf = buf[i+1:]
		}
		fn(strings.ToValidUTF8(string(buf), "�"))
		buf = buf[:0]
	}
}

// writeAtomic replaces a file in one step, so a reader never sees half of it.
func writeAtomic(file string, data []byte, mode os.FileMode, uid, gid int) error {
	f, err := os.CreateTemp(filepath.Dir(file), ".iwos-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_, err = f.Write(data)
	err = errors.Join(err, f.Chmod(mode), f.Chown(uid, gid), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// relink points a symlink somewhere else in one step.
func relink(target, link string) error {
	tmp := link + ".new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}
