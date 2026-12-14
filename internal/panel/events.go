package panel

import (
	"encoding/json"
	"sync"
)

// Event is one server-sent event.
type Event struct {
	Type string
	JSON string
}

// Broadcaster fans panel events out to every open SSE connection. Subscribers
// that fall behind are dropped rather than blocking the publisher.
type Broadcaster struct {
	mu     sync.Mutex
	subs   map[int]chan Event
	next   int
	closed bool
}

// NewBroadcaster returns an empty Broadcaster.
func NewBroadcaster() *Broadcaster {
	return &Broadcaster{subs: make(map[int]chan Event)}
}

// maxSubscribers bounds how many SSE connections may be open at once. Each one
// holds a goroutine and a buffered channel for as long as the tab is open, so
// the panel must not be a way to exhaust them.
const maxSubscribers = 8

// Subscribe registers a subscriber and returns its channel plus a cancel func.
// It returns nil when the limit is reached or the broadcaster has been closed,
// and the caller must refuse the request.
func (b *Broadcaster) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 16)
	b.mu.Lock()
	// After Close, no new subscriber may be registered: otherwise a request
	// arriving during shutdown would get a channel nobody will ever close, and
	// its handler would hold http.Server.Shutdown open until it times out.
	if b.closed || len(b.subs) >= maxSubscribers {
		b.mu.Unlock()
		return nil, nil
	}
	id := b.next
	b.next++
	b.subs[id] = ch
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if c, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(c)
		}
		b.mu.Unlock()
	}
}

// Publish sends an event to every subscriber.
func (b *Broadcaster) Publish(eventType string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	ev := Event{Type: eventType, JSON: string(data)}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Slow consumer: drop it so one stuck tab cannot block the rest.
			delete(b.subs, id)
			close(ch)
		}
	}
}

// HasSubscribers reports whether at least one SSE client (such as the browser
// extension or side panel) is currently connected and receiving live events.
func (b *Broadcaster) HasSubscribers() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs) > 0
}

// Close drops every subscriber, closes their channels and stops accepting new
// ones, so SSE handlers return instead of holding http.Server.Shutdown open
// until it times out. It is idempotent, and after it Subscribe returns nil.
func (b *Broadcaster) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for id, ch := range b.subs {
		delete(b.subs, id)
		close(ch)
	}
}
