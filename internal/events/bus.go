// Package events provides an in-memory pub/sub bus used to fan out log lines,
// process state changes, and feishu message events to SSE subscribers.
package events

import (
	"sync"
	"sync/atomic"
	"time"
)

// Event is the unit of data published on the bus.
type Event struct {
	Topic   string         `json:"topic"`
	Time    time.Time      `json:"ts"`
	Payload map[string]any `json:"payload"`
}

// New creates an empty bus ready to accept subscribers.
func New() *Bus {
	return &Bus{}
}

// Bus is a fan-out pub/sub. Subscribers each get their own buffered channel; a
// slow subscriber drops oldest events rather than blocking publishers.
type Bus struct {
	mu      sync.RWMutex
	nextID  atomic.Uint64
	subs    map[uint64]*sub
	closed  atomic.Bool
	history ringBuf // last N events for late joiners
}

type sub struct {
	id     uint64
	ch     chan Event
	topics map[string]struct{} // empty = all topics
}

// ringBuf keeps the last capacity events for late joiners.
type ringBuf struct {
	mu       sync.Mutex
	data     []Event
	cap      int
	idx      int
	full     bool
}

func (r *ringBuf) push(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cap == 0 {
		r.cap = 512
		r.data = make([]Event, r.cap)
	}
	r.data[r.idx] = ev
	r.idx = (r.idx + 1) % r.cap
	if r.idx == 0 {
		r.full = true
	}
}

func (r *ringBuf) snapshot() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		out := make([]Event, r.idx)
		copy(out, r.data[:r.idx])
		return out
	}
	out := make([]Event, r.cap)
	copy(out, r.data[r.idx:])
	copy(out[r.cap-r.idx:], r.data[:r.idx])
	return out
}

// Subscribe returns a channel that receives events matching any of the given
// topics (empty = all). The returned cancel func must be called to release
// resources.
func (b *Bus) Subscribe(topics ...string) (<-chan Event, func()) {
	ch := make(chan Event, 256)
	s := &sub{
		id:     b.nextID.Add(1),
		ch:     ch,
		topics: map[string]struct{}{},
	}
	for _, t := range topics {
		s.topics[t] = struct{}{}
	}

	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[uint64]*sub{}
	}
	b.subs[s.id] = s
	b.mu.Unlock()

	cancel := func() {
		b.mu.Lock()
		if _, ok := b.subs[s.id]; ok {
			delete(b.subs, s.id)
			close(s.ch)
		}
		b.mu.Unlock()
	}
	return ch, cancel
}

// Publish sends an event to all matching subscribers. Non-blocking: if a
// subscriber's channel is full, the oldest event in its channel is dropped.
func (b *Bus) Publish(topic string, payload map[string]any) {
	if b.closed.Load() {
		return
	}
	ev := Event{Topic: topic, Time: time.Now(), Payload: payload}
	b.history.push(ev)

	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, s := range b.subs {
		if len(s.topics) > 0 {
			if _, ok := s.topics[topic]; !ok {
				continue
			}
		}
		select {
		case s.ch <- ev:
		default:
			// drop oldest to make room
			select {
			case <-s.ch:
			default:
			}
			select {
			case s.ch <- ev:
			default:
			}
		}
	}
}

// Recent returns the last events in the history buffer (most recent last).
func (b *Bus) Recent() []Event {
	return b.history.snapshot()
}

// Close releases the bus. Further publishes are no-ops.
func (b *Bus) Close() {
	b.closed.Store(true)
	b.mu.Lock()
	for _, s := range b.subs {
		close(s.ch)
	}
	b.subs = nil
	b.mu.Unlock()
}
