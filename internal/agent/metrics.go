package agent

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// sampler turns the kernel's running counters into rates.
type sampler struct {
	at          time.Time
	busy, total uint64
	in, out     uint64
}

func (s *sampler) sample() wire.Metrics {
	now := time.Now()
	m := wire.Metrics{At: now.UTC()}

	busy, total := cpuTimes()
	if s.total > 0 && total > s.total {
		m.CPU = 100 * float64(busy-min(s.busy, busy)) / float64(total-s.total)
	}
	in, out := netBytes()
	if dt := now.Sub(s.at).Seconds(); !s.at.IsZero() && dt > 0 {
		if in >= s.in {
			m.NetIn = float64(in-s.in) / dt
		}
		if out >= s.out {
			m.NetOut = float64(out-s.out) / dt
		}
	}
	s.at, s.busy, s.total, s.in, s.out = now, busy, total, in, out

	if f := strings.Fields(readFile("/proc/loadavg")); len(f) > 0 {
		m.Load1, _ = strconv.ParseFloat(f[0], 64)
	}
	if f := strings.Fields(readFile("/proc/uptime")); len(f) > 0 {
		u, _ := strconv.ParseFloat(f[0], 64)
		m.Uptime = int64(u)
	}
	mem := memInfo()
	m.MemTotal = mem["MemTotal"]
	m.MemUsed = m.MemTotal - min(mem["MemAvailable"], m.MemTotal)
	var st syscall.Statfs_t
	if syscall.Statfs("/", &st) == nil {
		bs := uint64(st.Bsize)
		m.DiskTotal = st.Blocks * bs
		m.DiskUsed = (st.Blocks - st.Bfree) * bs
	}
	return m
}

func diskFree(p string) (uint64, error) {
	var st syscall.Statfs_t
	err := syscall.Statfs(p, &st)
	return st.Bavail * uint64(st.Bsize), err
}

func (a *Agent) hello() wire.Hello {
	h := wire.Hello{Version: a.Version, Mode: a.mode(), Supported: supported(), CyberPanel: a.cyberStatus().Found, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), MemTotal: memInfo()["MemTotal"]}
	h.Hostname, _ = os.Hostname()
	for l := range strings.Lines(readFile("/etc/os-release")) {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			h.OS = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return h
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func cpuTimes() (busy, total uint64) {
	line, _, _ := strings.Cut(readFile("/proc/stat"), "\n")
	f := strings.Fields(line)
	for i := 1; i < len(f) && i <= 8; i++ { // guest time is already part of user time
		v, _ := strconv.ParseUint(f[i], 10, 64)
		total += v
		if i != 4 && i != 5 { // idle, iowait
			busy += v
		}
	}
	return
}

func memInfo() map[string]uint64 {
	out := map[string]uint64{}
	for l := range strings.Lines(readFile("/proc/meminfo")) {
		k, v, ok := strings.Cut(l, ":")
		if f := strings.Fields(v); ok && len(f) > 0 {
			n, _ := strconv.ParseUint(f[0], 10, 64)
			out[k] = n * 1024
		}
	}
	return out
}

func netBytes() (in, out uint64) {
	for l := range strings.Lines(readFile("/proc/net/dev")) {
		name, rest, ok := strings.Cut(l, ":")
		name = strings.TrimSpace(name)
		f := strings.Fields(rest)
		if !ok || len(f) < 9 || name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "br-") {
			continue
		}
		i, _ := strconv.ParseUint(f[0], 10, 64)
		o, _ := strconv.ParseUint(f[8], 10, 64)
		in, out = in+i, out+o
	}
	return
}
