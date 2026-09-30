package daemon

import (
	"encoding/json"
	"sync"
)

type sse struct {
	typ  string
	data []byte
}

// broker fans events out to the connected UIs.
type broker struct {
	mu   sync.Mutex
	subs map[chan sse]struct{}
}

func newBroker() *broker { return &broker{subs: map[chan sse]struct{}{}} }

func (b *broker) subscribe() (chan sse, func()) {
	ch := make(chan sse, 256)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

func (b *broker) publish(typ string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- sse{typ, data}:
		default:
			// A stalled client misses events; it resynchronises with
			// the periodic state refresh.
		}
	}
}
