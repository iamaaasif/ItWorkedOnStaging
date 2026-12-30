package panel

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Every server says how busy it is every few seconds. That is added up in
// memory and written down every 5 minutes for all servers at once, so the
// panel's disk has little to do.

const day = 86400

// usageSteps are how long a row stands for, and how long it is kept.
var usageSteps = []struct{ step, keep int64 }{{300, 3 * day}, {3600, 100 * day}, {day, 730 * day}}

type usageSum struct {
	n                              int64
	cpu, cpuMax, mem, memTotal     float64
	disk, diskTotal, netIn, netOut float64
}

type usageBook struct {
	mu   sync.Mutex
	open map[string]*usageSum // server id -> what isn't written yet
}

func (b *usageBook) add(id string, m wire.Metrics) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open == nil {
		b.open = map[string]*usageSum{}
	}
	u := b.open[id]
	if u == nil {
		u = &usageSum{}
		b.open[id] = u
	}
	u.n++
	u.cpu += m.CPU
	u.cpuMax = max(u.cpuMax, m.CPU)
	u.mem += float64(m.MemUsed)
	u.disk += float64(m.DiskUsed)
	u.memTotal, u.diskTotal = float64(m.MemTotal), float64(m.DiskTotal)
	u.netIn += m.NetIn
	u.netOut += m.NetOut
}

// writeUsage adds what came in since the last time to the open row of each
// step.
func (p *Panel) writeUsage(ctx context.Context) error {
	p.usage.mu.Lock()
	sums := p.usage.open
	p.usage.open = nil
	p.usage.mu.Unlock()
	if len(sums) == 0 {
		return nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// What came in belongs to the 5 minutes that just went by.
	at := now() - 1
	for id, u := range sums {
		for _, s := range usageSteps {
			// A server that was removed meanwhile is left out.
			if _, err := tx.ExecContext(ctx, `INSERT INTO usage(server_id,step,at,n,cpu,cpu_max,mem,mem_total,disk,disk_total,net_in,net_out)
				SELECT id,?,?,?,?,?,?,?,?,?,?,? FROM servers WHERE id=?
				ON CONFLICT DO UPDATE SET n=n+excluded.n,cpu=cpu+excluded.cpu,cpu_max=max(cpu_max,excluded.cpu_max),mem=mem+excluded.mem,mem_total=excluded.mem_total,
				disk=disk+excluded.disk,disk_total=excluded.disk_total,net_in=net_in+excluded.net_in,net_out=net_out+excluded.net_out`,
				s.step, at-at%s.step, u.n, u.cpu, u.cpuMax, u.mem, u.memTotal, u.disk, u.diskTotal, u.netIn, u.netOut, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (p *Panel) cleanUsage(ctx context.Context) error {
	for _, s := range usageSteps {
		// The server comes first in the key, so say which.
		if _, err := p.db.ExecContext(ctx, "DELETE FROM usage WHERE server_id IN (SELECT id FROM servers) AND step=? AND at<?", s.step, now()-s.keep); err != nil {
			return err
		}
	}
	return nil
}

type usagePoint struct {
	At        int64   `json:"at"`
	CPU       float64 `json:"cpu"`
	CPUMax    float64 `json:"cpuMax"`
	Mem       float64 `json:"mem"`
	MemTotal  float64 `json:"memTotal"`
	Disk      float64 `json:"disk"`
	DiskTotal float64 `json:"diskTotal"`
	NetIn     float64 `json:"netIn"`
	NetOut    float64 `json:"netOut"`
}

// usageRanges say which rows a view takes, and how many of them become one
// point.
var usageRanges = map[string]struct{ back, step, point int64 }{
	"day":   {day, 300, 300},
	"week":  {7 * day, 3600, 3600},
	"month": {30 * day, 3600, 3 * 3600},
	"year":  {365 * day, day, day},
}

func (p *Panel) handleUsage(w http.ResponseWriter, r *http.Request, s *session) error {
	v, ok := usageRanges[r.URL.Query().Get("range")]
	if !ok {
		return userErr(400, "Pick day, week, month or year.")
	}
	from := now() - v.back
	l, err := rows(r.Context(), p.db, func(r *sql.Rows, u *usagePoint) error {
		return r.Scan(&u.At, &u.CPU, &u.CPUMax, &u.Mem, &u.MemTotal, &u.Disk, &u.DiskTotal, &u.NetIn, &u.NetOut)
	}, `SELECT at-at%? AS t,sum(cpu)/sum(n),max(cpu_max),sum(mem)/sum(n),max(mem_total),sum(disk)/sum(n),max(disk_total),sum(net_in)/sum(n),sum(net_out)/sum(n)
		FROM usage WHERE server_id=? AND step=? AND at>=? GROUP BY t ORDER BY t`, v.point, r.PathValue("sid"), v.step, from-from%v.point)
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"from": from, "to": time.Now().Unix(), "step": v.point, "points": l})
}
