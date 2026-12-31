package wire

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// other connects a Peer to a server that somebody took over, which answers a
// request as it likes.
func other(t *testing.T, answer func(ws *websocket.Conn, id uint64)) (*Peer, chan error) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			_, b, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var f frame
			if json.Unmarshal(b, &f) == nil && f.Type == "req" {
				answer(ws, f.ID)
			}
		}
	}))
	t.Cleanup(s.Close)
	ws, _, err := websocket.Dial(t.Context(), s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, ended := NewPeer(ws, nil, nil), make(chan error, 1)
	go func() { ended <- p.Run(t.Context()) }()
	t.Cleanup(p.Close)
	return p, ended
}

func write(ws *websocket.Conn, f frame) error {
	b, _ := json.Marshal(f)
	return ws.Write(context.Background(), websocket.MessageText, b)
}

func TestAnsweringTwiceDoesNotBlockTheLink(t *testing.T) {
	p, _ := other(t, func(ws *websocket.Conn, id uint64) {
		for range 5 {
			_ = write(ws, frame{Type: "res", ID: id, Body: json.RawMessage(`1`)})
		}
	})
	for range 20 {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		if err := p.Call(ctx, "x", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		stop()
	}
}

func TestTooMuchOutputEndsTheLink(t *testing.T) {
	big := json.RawMessage(`"` + strings.Repeat("x", 4<<20) + `"`)
	p, ended := other(t, func(ws *websocket.Conn, id uint64) {
		for write(ws, frame{Type: "chunk", ID: id, Body: big}) == nil {
		}
	})
	slow := make(chan struct{})
	defer close(slow)
	go func() { _ = p.Call(t.Context(), "x", nil, nil, func(json.RawMessage) { <-slow }) }()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "more output") {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the panel goes on taking it in")
	}
}
