// Package wire is the protocol spoken between the panel and its agents: JSON
// frames over one WebSocket, multiplexing requests, streamed output and events.
package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxFrame    = 8 << 20
	pingEvery   = 20 * time.Second
	pingTimeout = 15 * time.Second
	sendTimeout = 30 * time.Second
	chunkBuffer = 512
	window      = 256 // chunks a sender may be ahead of its reader; less than chunkBuffer
	ackEvery    = 64
	maxQueued   = 64 << 20 // bytes of one answer that wait for a slow reader; a full window is half of that
)

// ErrClosed is returned by calls that were in flight when the link dropped.
var ErrClosed = errors.New("agent link closed")

type frame struct {
	Type string          `json:"t"` // req, res, chunk, ack, cancel, event
	ID   uint64          `json:"id,omitempty"`
	Op   string          `json:"op,omitempty"`
	Body json.RawMessage `json:"body,omitempty"`
	Err  string          `json:"err,omitempty"`
	N    int             `json:"n,omitempty"` // chunks consumed, in an ack
}

// serving is a request being answered. credit is what keeps a slow reader from
// piling up output: sending a chunk takes one, an ack gives them back.
type serving struct {
	cancel context.CancelFunc
	credit chan struct{}
}

// Handler answers one request. emit streams partial output back to the caller.
type Handler func(ctx context.Context, op string, body json.RawMessage, emit func(any) error) (any, error)

// EventFunc receives one-way messages.
type EventFunc func(op string, body json.RawMessage)

type call struct {
	queued atomic.Int64 // bytes in chunks
	chunks chan json.RawMessage
	done   chan frame
	quit   chan struct{} // closed when the caller stops listening
}

// Peer is one end of a link. Both ends use the same type.
type Peer struct {
	ws      *websocket.Conn
	handler Handler
	onEvent EventFunc

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]*call
	running map[uint64]serving
	closed  chan struct{}
}

func NewPeer(ws *websocket.Conn, h Handler, ev EventFunc) *Peer {
	ws.SetReadLimit(maxFrame)
	return &Peer{ws: ws, handler: h, onEvent: ev,
		pending: map[uint64]*call{}, running: map[uint64]serving{}, closed: make(chan struct{})}
}

func (p *Peer) send(ctx context.Context, f frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	return p.ws.Write(ctx, websocket.MessageText, b)
}

// Event sends a one-way message.
func (p *Peer) Event(ctx context.Context, op string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return p.send(ctx, frame{Type: "event", Op: op, Body: b})
}

// Call sends a request and waits for its answer. onChunk, when set, receives
// streamed output in order. Cancelling ctx cancels the work on the other side.
func (p *Peer) Call(ctx context.Context, op string, in, out any, onChunk func(json.RawMessage)) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	c := &call{chunks: make(chan json.RawMessage, chunkBuffer), done: make(chan frame, 1), quit: make(chan struct{})}
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	p.pending[id] = c
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		close(c.quit)
	}()
	// The write must not be tied to ctx: cancelling a write in progress would
	// close the whole connection for everyone else.
	if err := p.send(context.Background(), frame{Type: "req", ID: id, Op: op, Body: body}); err != nil {
		return fmt.Errorf("%w: %v", ErrClosed, err)
	}
	seen := 0
	chunk := func(b json.RawMessage) {
		c.queued.Add(-int64(len(b)))
		if onChunk != nil {
			onChunk(b)
		}
		if seen++; seen%ackEvery == 0 {
			_ = p.send(context.Background(), frame{Type: "ack", ID: id, N: ackEvery})
		}
	}
	for {
		select {
		case b := <-c.chunks:
			chunk(b)
		case f := <-c.done:
			for {
				select {
				case b := <-c.chunks:
					chunk(b)
					continue
				default:
				}
				break
			}
			if f.Err != "" {
				return errors.New(f.Err)
			}
			if out != nil && len(f.Body) > 0 {
				return json.Unmarshal(f.Body, out)
			}
			return nil
		case <-ctx.Done():
			_ = p.send(context.Background(), frame{Type: "cancel", ID: id})
			return ctx.Err()
		case <-p.closed:
			return ErrClosed
		}
	}
}

// Run reads frames until the link drops. It returns the reason.
func (p *Peer) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // cancels every request still running on this side
	defer close(p.closed)
	defer p.ws.CloseNow()

	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pc, stop := context.WithTimeout(ctx, pingTimeout)
				err := p.ws.Ping(pc)
				stop()
				if err != nil {
					p.ws.CloseNow()
					return
				}
			}
		}
	}()

	for {
		_, b, err := p.ws.Read(ctx)
		if err != nil {
			return err
		}
		var f frame
		if err := json.Unmarshal(b, &f); err != nil {
			return fmt.Errorf("bad frame: %w", err)
		}
		switch f.Type {
		case "req":
			p.serve(ctx, f)
		case "cancel":
			p.mu.Lock()
			sv, ok := p.running[f.ID]
			p.mu.Unlock()
			if ok {
				sv.cancel()
			}
		case "ack":
			p.mu.Lock()
			sv := p.running[f.ID]
			p.mu.Unlock()
			for range min(f.N, window) {
				select {
				case <-sv.credit:
				default:
				}
			}
		case "event":
			if p.onEvent != nil {
				p.onEvent(f.Op, f.Body)
			}
		case "chunk", "res":
			p.mu.Lock()
			c := p.pending[f.ID]
			p.mu.Unlock()
			if c == nil {
				continue
			}
			if f.Type == "res" {
				select {
				case c.done <- f:
				default: // it was answered already
				}
				continue
			}
			if c.queued.Add(int64(len(f.Body))) > maxQueued {
				return errors.New("more output than was asked for")
			}
			select {
			case c.chunks <- f.Body:
			case <-c.quit:
			}
		}
	}
}

func (p *Peer) serve(ctx context.Context, f frame) {
	ctx, cancel := context.WithCancel(ctx)
	sv := serving{cancel, make(chan struct{}, window)}
	p.mu.Lock()
	p.running[f.ID] = sv
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			delete(p.running, f.ID)
			p.mu.Unlock()
			cancel()
		}()
		res := frame{Type: "res", ID: f.ID}
		out, err := p.safeHandle(ctx, f, sv.credit)
		if err != nil {
			res.Err = err.Error()
		} else if out != nil {
			if res.Body, err = json.Marshal(out); err != nil {
				res.Err = err.Error()
			}
		}
		_ = p.send(context.Background(), res)
	}()
}

func (p *Peer) safeHandle(ctx context.Context, f frame, credit chan struct{}) (out any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error in %s: %v", f.Op, r)
			debug.PrintStack()
		}
	}()
	if p.handler == nil {
		return nil, errors.New("this side accepts no requests")
	}
	return p.handler(ctx, f.Op, f.Body, func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		select {
		case credit <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		return p.send(context.Background(), frame{Type: "chunk", ID: f.ID, Body: b})
	})
}

// Close drops the link.
func (p *Peer) Close() { _ = p.ws.CloseNow() }
