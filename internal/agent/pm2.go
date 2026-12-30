package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// The agent talks to a running PM2 over its own socket, the way the pm2 command
// does. Running that command could start a second PM2, and needs the Node.js
// version that belongs to it.

type pm2Daemon struct {
	home, user string
	uid        int
}

var pm2Title = regexp.MustCompile(`^PM2 v[^:]*: God Daemon \((/[^)]*)\)`)

func pm2Daemons(ps map[int]proc) (out []pm2Daemon) {
	for _, p := range ps {
		if len(p.args) == 0 {
			continue
		}
		m := pm2Title.FindStringSubmatch(p.args[0])
		if m == nil {
			continue
		}
		d := pm2Daemon{home: filepath.Clean(m[1]), user: owner(p.pid)}
		u, err := user.Lookup(d.user)
		if err != nil {
			continue
		}
		d.uid, _ = strconv.Atoi(u.Uid)
		out = append(out, d)
	}
	return out
}

// pm2Proc has only what the agent uses. The rest, with the app's env vars, is
// dropped while reading.
type pm2Proc struct {
	PID   int    `json:"pid"`
	Name  string `json:"name"`
	PMID  int    `json:"pm_id"`
	Monit struct {
		Memory uint64 `json:"memory"`
	} `json:"monit"`
	Env struct {
		Status   string          `json:"status"`
		Dir      string          `json:"pm_cwd"`
		Script   string          `json:"pm_exec_path"`
		Mode     string          `json:"exec_mode"`
		Restarts int             `json:"restart_time"`
		Uptime   int64           `json:"pm_uptime"`
		Out      string          `json:"pm_out_log_path"`
		Err      string          `json:"pm_err_log_path"`
		Both     string          `json:"pm_log_path"`
		Module   json.RawMessage `json:"pmx_module"`
	} `json:"pm2_env"`
}

const pm2Most = 32 << 20

// call runs one of PM2's methods. A message is a count and that many parts, each
// with its length before it; the last part is a number that the answer repeats.
func (d pm2Daemon) call(ctx context.Context, method string, arg, out any) error {
	c, err := dialAs(filepath.Join(d.home, "rpc.sock"), d.uid)
	if err != nil {
		return errors.New("PM2 of " + d.user + " doesn't answer")
	}
	defer c.Close()
	end, ok := ctx.Deadline()
	if !ok {
		end = time.Now().Add(2 * time.Minute)
	}
	_ = c.SetDeadline(end)
	defer context.AfterFunc(ctx, func() { c.Close() })()
	req, err := json.Marshal(map[string]any{"type": "call", "method": method, "args": []any{arg}})
	if err != nil {
		return err
	}
	msg := []byte{1<<4 | 2}
	for _, part := range [][]byte{append([]byte("j:"), req...), []byte("s:iwos:1")} {
		msg = append(binary.BigEndian.AppendUint32(msg, uint32(len(part))), part...)
	}
	if _, err := c.Write(msg); err != nil {
		return err
	}
	part, err := pm2Answer(c)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("PM2 of " + d.user + " gave no answer: " + err.Error())
	}
	var res struct {
		Error json.RawMessage
		Args  []json.RawMessage
	}
	if err := json.Unmarshal(part, &res); err != nil {
		return errors.New("PM2 gave an answer the panel can't read")
	}
	if len(res.Error) > 0 {
		var text string
		if json.Unmarshal(res.Error, &text) != nil {
			text = string(res.Error)
		}
		return errors.New("PM2: " + text)
	}
	if out == nil || len(res.Args) == 0 {
		return nil
	}
	return json.Unmarshal(res.Args[0], out)
}

func pm2Answer(r io.Reader) ([]byte, error) {
	head := make([]byte, 5)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if head[0]>>4 != 1 || head[0]&15 == 0 || n > pm2Most {
		return nil, errors.New("it isn't one of PM2's")
	}
	part := make([]byte, n)
	if _, err := io.ReadFull(r, part); err != nil {
		return nil, err
	}
	part, ok := bytes.CutPrefix(part, []byte("j:"))
	if !ok {
		return nil, errors.New("it isn't one of PM2's")
	}
	return part, nil
}

func (d pm2Daemon) list(ctx context.Context) ([]pm2Proc, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var l, out []pm2Proc
	if err := d.call(ctx, "getMonitorData", map[string]any{}, &l); err != nil {
		return nil, err
	}
	for _, p := range l {
		if m := string(p.Env.Module); p.Name != "" && (m == "" || m == "false" || m == "null") { // PM2's own add-ons
			out = append(out, p)
		}
	}
	return out, nil
}
