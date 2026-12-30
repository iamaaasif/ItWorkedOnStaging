package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

type Job struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	AppID    int64  `json:"appId"`
	ServerID string `json:"serverId"`
	Status   string `json:"status"` // running, ok, failed, cancelled, interrupted
	Error    string `json:"error"`
	By       string `json:"by"`
	Started  int64  `json:"started"`
	Finished int64  `json:"finished"`
}

type JobLine struct {
	Seq  int    `json:"seq"`
	At   int64  `json:"at"`
	Step string `json:"step"`
	Line string `json:"line"`
	Done bool   `json:"done"`
	Ms   int64  `json:"ms"`
}

const (
	jobLimit    = time.Hour
	maxJobLines = 20000
)

// start runs fn in the background as a job people can watch.
func (p *Panel) start(j Job, fn func(ctx context.Context, out func(wire.Progress)) error) (*Job, error) {
	j.Status, j.Started = "running", now()
	res, err := p.db.Exec("INSERT INTO jobs(kind,title,app_id,server_id,status,by,started_at) VALUES(?,?,?,?,?,?,?)",
		j.Kind, j.Title, j.AppID, j.ServerID, j.Status, j.By, j.Started)
	if err != nil {
		return nil, err
	}
	j.ID, _ = res.LastInsertId()
	ctx, cancel := context.WithTimeout(p.ctx, jobLimit)
	p.jobMu.Lock()
	done := make(chan struct{})
	p.jobStop[j.ID], p.jobDone[j.ID] = cancel, done
	p.jobMu.Unlock()
	p.bus.publish("job", j)
	started := j
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		seq := 0
		out := func(l wire.Progress) {
			if seq++; seq > maxJobLines && !l.Done {
				return
			}
			jl := JobLine{seq, now(), l.Step, l.Line, l.Done, l.Ms}
			if _, err := p.db.Exec("INSERT INTO job_lines VALUES(?,?,?,?,?,?,?)", j.ID, jl.Seq, jl.At, jl.Step, jl.Line, jl.Done, jl.Ms); err != nil {
				p.Log.Error("job line", "job", j.ID, "err", err)
			}
			p.bus.publish(fmt.Sprintf("job:%d", j.ID), jl)
		}
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("internal error: %v", r)
				}
			}()
			return fn(ctx, out)
		}()
		j.Finished, j.Status = now(), "ok"
		if err != nil {
			j.Status, j.Error = "failed", err.Error()
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				j.Error = "took longer than an hour, so it was stopped"
			case errors.Is(err, context.Canceled) && p.ctx.Err() != nil:
				j.Status, j.Error = "interrupted", "the panel was restarted"
			case errors.Is(err, context.Canceled):
				j.Status, j.Error = "cancelled", "cancelled"
			}
		}
		cancel()
		if _, err := p.db.Exec("UPDATE jobs SET status=?,error=?,finished_at=? WHERE id=?", j.Status, j.Error, j.Finished, j.ID); err != nil {
			p.Log.Error("job end", "job", j.ID, "err", err)
		}
		p.jobMu.Lock()
		delete(p.jobStop, j.ID)
		delete(p.jobDone, j.ID)
		p.jobMu.Unlock()
		close(done)
		p.bus.publish("job", j)
	}()
	return &started, nil
}

// wait returns when a job has ended.
func (p *Panel) wait(ctx context.Context, id int64) {
	p.jobMu.Lock()
	done := p.jobDone[id]
	p.jobMu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

const jobCols = "id,kind,title,app_id,server_id,status,error,by,started_at,finished_at"

func scanJob(r *sql.Rows, j *Job) error {
	return r.Scan(&j.ID, &j.Kind, &j.Title, &j.AppID, &j.ServerID, &j.Status, &j.Error, &j.By, &j.Started, &j.Finished)
}

func (p *Panel) job(ctx context.Context, id int64) (*Job, error) {
	js, err := rows(ctx, p.db, scanJob, "SELECT "+jobCols+" FROM jobs WHERE id=? AND "+inJobs(ctx), id)
	if err != nil {
		return nil, err
	}
	if len(js) == 0 {
		return nil, errNotFound
	}
	return &js[0], nil
}

func (p *Panel) handleJobs(w http.ResponseWriter, r *http.Request, s *session) error {
	js, err := rows(r.Context(), p.db, scanJob, "SELECT "+jobCols+" FROM jobs WHERE "+inJobs(r.Context())+" ORDER BY id DESC LIMIT 100")
	if err != nil {
		return err
	}
	return reply(w, js)
}

func (p *Panel) handleJobCancel(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if _, err := p.job(r.Context(), id); err != nil {
		return err
	}
	p.jobMu.Lock()
	stop := p.jobStop[id]
	p.jobMu.Unlock()
	if stop == nil {
		return userErr(http.StatusConflict, "That job has already finished.")
	}
	stop()
	p.log(r, s, "job.cancel", fmt.Sprintf("job %d", id), "")
	return reply(w, nil)
}

// handleJobStream sends everything a job has said so far, then follows it.
func (p *Panel) handleJobStream(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	topic := fmt.Sprintf("job:%d", id)
	// Subscribe before reading, so no line falls between the two.
	ch, stop := p.bus.subscribe(func(t string) bool { return t == topic || t == "job" })
	defer stop()
	j, err := p.job(r.Context(), id)
	if err != nil {
		return err
	}
	lines, err := rows(r.Context(), p.db, func(r *sql.Rows, l *JobLine) error {
		return r.Scan(&l.Seq, &l.At, &l.Step, &l.Line, &l.Done, &l.Ms)
	}, "SELECT seq,at,step,line,done,ms FROM job_lines WHERE job_id=? ORDER BY seq", id)
	if err != nil {
		return err
	}
	st := newSSE(w)
	st.send("start", map[string]any{"job": j, "lines": lines})
	if j.Status != "running" {
		st.send("end", j)
		return nil
	}
	return st.follow(r.Context(), ch, func(e event) bool {
		if e.Topic == topic {
			st.sendRaw("line", e.Data)
			return true
		}
		var ev Job
		if json.Unmarshal(e.Data, &ev) == nil && ev.ID == id && ev.Status != "running" {
			st.sendRaw("end", e.Data)
			return false
		}
		return true
	})
}
