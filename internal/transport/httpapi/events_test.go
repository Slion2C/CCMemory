package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

func TestEmitEventDeduplicatesSequenceAfterGapRepair(t *testing.T) {
	after := int64(10)
	var written []int64
	write := func(event sessions.HubEvent) bool {
		written = append(written, event.Seq)
		return true
	}
	if !emitEvent(after, sessions.HubEvent{Seq: 11}, write, &after) {
		t.Fatal("first event was rejected")
	}
	if after != 11 || len(written) != 1 || written[0] != 11 {
		t.Fatalf("first event = after %d written %v", after, written)
	}
	if !emitEvent(after, sessions.HubEvent{Seq: 11}, write, &after) {
		t.Fatal("duplicate event was treated as a write failure")
	}
	if !emitEvent(after, sessions.HubEvent{Seq: 10}, write, &after) {
		t.Fatal("older event was treated as a write failure")
	}
	if len(written) != 1 {
		t.Fatalf("duplicate sequence was written: %v", written)
	}
}

// failingEventService lets the replay query fail after the SSE preamble was
// already flushed.
type failingEventService struct{}

func (failingEventService) SubscribeEvents() (<-chan sessions.HubEvent, func()) {
	stream := make(chan sessions.HubEvent)
	return stream, func() { close(stream) }
}
func (failingEventService) LatestEventSeq(context.Context) (int64, error) {
	return 0, errors.New("private event store diagnostic")
}
func (failingEventService) EventsAfter(context.Context, []string, int64) ([]sessions.HubEvent, error) {
	return nil, errors.New("private event store diagnostic")
}
func (failingEventService) AuthorizeEvent([]string, sessions.HubEvent) (bool, error) {
	return true, nil
}
func (failingEventService) PublishEvent(sessions.HubEvent)     {}
func (failingEventService) EventRepoKey(string, string) string { return "" }

// Once ": connected" is flushed the response is a committed SSE stream. A
// failures after that point must close the stream, not append a JSON body that
// corrupts the event framing.
func TestEventsDoesNotAppendJSONAfterStreamFlush(t *testing.T) {
	srv, _, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Events = failingEventService{}
	admin := loginAdmin(t, srv)
	rec := hubCall(t, srv, http.MethodGet, "/api/events?lastEventId=5", "", "", "", headerCookie(admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("events status = %d", rec.Code)
	}
	if body := rec.Body.String(); body != ": connected\n\n" {
		t.Fatalf("events body = %q, want exactly one flushed SSE preamble", body)
	}
	if strings.Contains(rec.Body.String(), `"error"`) || strings.Contains(rec.Body.String(), "private") {
		t.Fatal("an SSE response got a JSON error body appended after flush")
	}
}
