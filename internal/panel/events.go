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
	mu   sync.Mutex
	subs map[int]chan Event
	next int
}

// NewBroadcaster returns an empty Broadcaster.
func NewBroadcaster() *Broadcaster {
	return &Broadcaster{subs: make(map[int]chan Event)}
}

// Subscribe registers a subscriber and returns its channel plus a cancel func.
func (b *Broadcaster) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 16)
	b.mu.Lock()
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
