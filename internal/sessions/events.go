package sessions

import "sync"

// EventBroker fans out durable history events and transient invalidation hints
// without blocking SQLite writers. Hints have Seq=0 and contain no identity.
type EventBroker struct {
	mu     sync.Mutex
	next   uint64
	latest int64
	subs   map[uint64]chan HubEvent
	closed bool
}

func NewEventBroker() *EventBroker { return &EventBroker{subs: map[uint64]chan HubEvent{}} }
func (b *EventBroker) Subscribe() (<-chan HubEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		ch := make(chan HubEvent)
		close(ch)
		return ch, func() {}
	}
	b.next++
	id := b.next
	ch := make(chan HubEvent, 64)
	b.subs[id] = ch
	return ch, func() {
		b.mu.Lock()
		if c, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(c)
		}
		b.mu.Unlock()
	}
}
func (b *EventBroker) Publish(e HubEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if e.Seq > b.latest {
		b.latest = e.Seq
	}
	for _, ch := range b.subs {
		select {
		case ch <- e:
		default:
			select {
			case <-ch:
			default:
				{
				}
			}
			select {
			case ch <- e:
			default:
				{
				}
			}
		}
	}
}
func (b *EventBroker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, ch := range b.subs {
		delete(b.subs, id)
		close(ch)
	}
}
