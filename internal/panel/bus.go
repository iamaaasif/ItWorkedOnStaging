package panel

import (
	"encoding/json"
	"sync"
)

type event struct {
	Topic string
	Data  json.RawMessage
}

// bus fans events out to open pages. A page that can't keep up loses events
// rather than slowing everyone down; it reloads its data when it reconnects.
type bus struct {
	mu   sync.Mutex
	subs map[chan event]func(string) bool
}

func (b *bus) subscribe(want func(topic string) bool) (<-chan event, func()) {
	ch := make(chan event, 256)
	b.mu.Lock()
	b.subs[ch] = want
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

func (b *bus) publish(topic string, v any) {
	d, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch, want := range b.subs {
		if want(topic) {
			select {
			case ch <- event{topic, d}:
			default:
			}
		}
	}
}
