package hub

import (
	"context"
	"sync"

	"agentrepo/internal/model"
)

// EventBroker fans out committed Hub events without allowing a slow SSE
// client to block the SQLite writer. A subscriber that falls behind receives
// a bounded stream and can reconnect with Last-Event-ID.
type EventBroker struct {
	mu     sync.Mutex
	next   uint64
	latest int64
	subs   map[uint64]chan model.HubEvent
	closed bool
}

func NewEventBroker() *EventBroker { return &EventBroker{subs: map[uint64]chan model.HubEvent{}} }

func (b *EventBroker) Subscribe() (<-chan model.HubEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		ch := make(chan model.HubEvent)
		close(ch)
		return ch, func() {}
	}
	b.next++
	id := b.next
	ch := make(chan model.HubEvent, 64)
	b.subs[id] = ch
	return ch, func() {
		b.mu.Lock()
		if existing, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(existing)
		}
		b.mu.Unlock()
	}
}

func (b *EventBroker) Publish(event model.HubEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if event.Seq > b.latest {
		b.latest = event.Seq
	}
	for _, ch := range b.subs {
		select {
		case ch <- event:
		default:
			// Keep the newest marker. The SSE handler notices a sequence gap
			// and reads the missing authorized events from SQLite.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- event:
			default:
			}
		}
	}
}

// Latest returns the highest sequence number observed by this process. It is
// only a fast path; callers that need persisted events after a restart should
// use Service.LatestEventSeq, which falls back to SQLite when this broker has
// not seen a publication yet.
func (b *EventBroker) Latest() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.latest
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

// EventsAfter filters the persistent event log against the same complete
// session collection used by Authorize/FilterSessions/Decide.
func (s *Service) EventsAfter(ctx context.Context, repos []string, after int64) ([]model.HubEvent, error) {
	events, err := s.store.ListEventsAfter(ctx, after)
	if err != nil {
		return nil, err
	}
	if FullAccess(repos) {
		return events, nil
	}
	items, _, err := s.List()
	if err != nil {
		return nil, err
	}
	out := make([]model.HubEvent, 0, len(events))
	visible := FilterSessions(items, repos)
	for _, event := range events {
		if eventVisible(visible, event) {
			out = append(out, event)
		}
	}
	return out, nil
}

// LatestEventSeq returns the current durable event high-water mark without
// returning the event payloads. A newly opened service has an empty broker, so
// the first request falls back to the persisted log and then subsequent live
// publications use the broker fast path.
func (s *Service) LatestEventSeq(ctx context.Context) (int64, error) {
	if s.events != nil {
		if latest := s.events.Latest(); latest > 0 {
			return latest, nil
		}
	}
	events, err := s.store.ListEventsAfter(ctx, 0)
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, event := range events {
		if event.Seq > latest {
			latest = event.Seq
		}
	}
	return latest, nil
}

func eventVisible(items []model.Session, event model.HubEvent) bool {
	if event.DeviceID == "" || event.SessionKey == "" {
		return false
	}
	for _, item := range items {
		if item.DeviceID == event.DeviceID && item.RepoKey == event.RepoKey && (item.SyncKey == event.SessionKey || (item.SyncKey == "" && item.Key == event.SessionKey)) {
			return true
		}
	}
	return false
}

// AuthorizeEvent applies repository grants to a single event. Missing or
// ambiguous session ownership is intentionally denied to restricted callers.
func (s *Service) AuthorizeEvent(repos []string, event model.HubEvent) (bool, error) {
	if FullAccess(repos) {
		return true, nil
	}
	items, _, err := s.List()
	if err != nil {
		return false, err
	}
	visible := FilterSessions(items, repos)
	return eventVisible(visible, event), nil
}
