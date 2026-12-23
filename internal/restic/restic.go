// Package restic runs the restic backup program. It fetches one pinned version
// and checks it, so every server and the panel use the same one.
package restic

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const version = "0.20.0"

var sums = map[string]string{
	"amd64": "0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7",
	"arm64": "1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef",
}

var install sync.Mutex

// Ensure returns the path of restic inside dir, downloading it on first use.
func Ensure(ctx context.Context, dir string) (string, error) {
	install.Lock()
	defer install.Unlock()
	bin := filepath.Join(dir, "restic-"+version)
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	want := sums[runtime.GOARCH]
	if want == "" {
		return "", errors.New("no restic build for " + runtime.GOARCH)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("https://github.com/restic/restic/releases/download/v%s/restic_%s_linux_%s.bz2", version, version, runtime.GOARCH), nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("couldn't download restic: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", errors.New("couldn't download restic: " + res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return "", err
	}
	if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != want {
		return "", errors.New("the restic download doesn't match its checksum")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".restic-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, bzip2.NewReader(bytes.NewReader(b)))
	if err = errors.Join(err, f.Chmod(0o755), f.Close()); err != nil {
		return "", err
	}
	return bin, os.Rename(f.Name(), bin)
}

// Restic works on one repository.
type Restic struct {
	Bin, Cache string
	Repo       wire.Repo
}

func (r Restic) cmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.Bin, append([]string{"--retry-lock=2m"}, args...)...)
	// Keys go in the environment, which other users can't read, not in arguments.
	cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+r.Repo.URL, "RESTIC_PASSWORD="+r.Repo.Password, "RESTIC_CACHE_DIR="+r.Cache,
		"AWS_ACCESS_KEY_ID="+r.Repo.KeyID, "AWS_SECRET_ACCESS_KEY="+r.Repo.Secret, "HOME="+r.Cache)
	if r.Repo.Region != "" {
		cmd.Env = append(cmd.Env, "AWS_DEFAULT_REGION="+r.Repo.Region)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) } // so it can remove its lock
	cmd.WaitDelay = 20 * time.Second
	return cmd
}

// tail keeps the end of what a program said about a failure.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 8<<10 {
		t.b = t.b[len(t.b)-(4<<10):]
	}
	return len(p), nil
}

func (r Restic) fail(ctx context.Context, err error, t *tail) error {
	late := errors.Is(ctx.Err(), context.DeadlineExceeded) && len(t.b) > 0
	if ctx.Err() != nil && !late { // when out of time, say what it was stuck on
		return ctx.Err()
	}
	msg := ""
	for l := range strings.Lines(string(t.b)) {
		var m struct{ Message string }
		l = strings.TrimSpace(l)
		if json.Unmarshal([]byte(l), &m) == nil && m.Message != "" {
			l = m.Message
		}
		if l != "" {
			msg = l
		}
	}
	if msg == "" {
		msg = err.Error()
	}
	return errors.New("restic: " + strings.TrimPrefix(msg, "Fatal: "))
}

func code(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}

// Output runs a command and returns what it prints.
func (r Restic) Output(ctx context.Context, args ...string) ([]byte, error) {
	var t tail
	var out bytes.Buffer
	cmd := r.cmd(ctx, args...)
	cmd.Stdout, cmd.Stderr = &out, &t
	if err := cmd.Run(); err != nil {
		return nil, r.fail(ctx, err, &t)
	}
	return out.Bytes(), nil
}

// Stream copies what a command prints to w.
func (r Restic) Stream(ctx context.Context, w io.Writer, args ...string) error {
	var t tail
	cmd := r.cmd(ctx, args...)
	cmd.Stdout, cmd.Stderr = w, &t
	if err := cmd.Run(); err != nil {
		return r.fail(ctx, err, &t)
	}
	return nil
}

// Open makes sure the repository exists and that the password fits it.
func (r Restic) Open(ctx context.Context) error {
	// Restic itself would keep trying for 15 minutes when the storage doesn't answer.
	whole := ctx
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var t tail
	cmd := r.cmd(ctx, "cat", "config")
	cmd.Stderr = &t
	err := cmd.Run()
	if err != nil && ctx.Err() != nil && whole.Err() == nil {
		return errors.New("the backup storage didn't answer for 2 minutes")
	}
	switch code(err) {
	case 10: // no repository there yet
		_, err := r.Output(ctx, "init")
		return err
	case 12:
		return errors.New("the recovery key doesn't fit the backups already in this folder")
	}
	if err != nil {
		return r.fail(ctx, err, &t)
	}
	_, _ = r.Output(ctx, "unlock") // only locks left by runs that died
	return nil
}

// Backup stores paths as one snapshot.
func (r Restic) Backup(ctx context.Context, host, tag string, paths, exclude []string, line func(string)) (*wire.Snapshot, error) {
	args := []string{"backup", "--json", "--quiet", "--host", host, "--tag", tag, "--exclude-caches"}
	for _, e := range exclude {
		args = append(args, "--exclude", e)
	}
	args = append(append(args, "--"), paths...)
	var t tail
	cmd := r.cmd(ctx, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = &t
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var snap *wire.Snapshot
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var m struct {
			Type  string `json:"message_type"`
			ID    string `json:"snapshot_id"`
			Total int64  `json:"total_bytes_processed"`
			Added int64  `json:"data_added_packed"`
			Files int64  `json:"total_files_processed"`
		}
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Type == "summary" {
			snap = &wire.Snapshot{ID: m.ID, At: time.Now().UTC(), Bytes: m.Total, Added: m.Added}
			line(fmt.Sprintf("Stored %d files as snapshot %.8s", m.Files, m.ID))
		}
	}
	err = cmd.Wait()
	if code(err) == 3 && snap != nil { // complete apart from files that vanished or couldn't be read
		line("Warning: " + r.fail(ctx, err, &t).Error())
		return snap, nil
	}
	if err != nil {
		return nil, r.fail(ctx, err, &t)
	}
	if snap == nil {
		return nil, errors.New("restic didn't report a snapshot")
	}
	return snap, nil
}

// Prune drops snapshots that the keep rules don't cover, and lists the rest.
func (r Restic) Prune(ctx context.Context, tag string, k wire.Keep) ([]string, error) {
	if k.Last+k.Daily+k.Weekly+k.Monthly > 0 {
		if _, err := r.Output(ctx, "forget", "--quiet", "--prune", "--tag", tag, "--group-by", "tags",
			fmt.Sprintf("--keep-last=%d", max(1, k.Last)), fmt.Sprintf("--keep-daily=%d", k.Daily),
			fmt.Sprintf("--keep-weekly=%d", k.Weekly), fmt.Sprintf("--keep-monthly=%d", k.Monthly)); err != nil {
			return nil, err
		}
	}
	return r.List(ctx, tag)
}

func (r Restic) List(ctx context.Context, tag string) ([]string, error) {
	b, err := r.Output(ctx, "snapshots", "--json", "--no-lock", "--tag", tag)
	if err != nil {
		return nil, err
	}
	var l []struct{ ID string }
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	out := []string{}
	for _, s := range l {
		out = append(out, s.ID)
	}
	return out, nil
}

func (r Restic) Forget(ctx context.Context, id string) error {
	_, err := r.Output(ctx, "forget", "--quiet", "--prune", id)
	return err
}
