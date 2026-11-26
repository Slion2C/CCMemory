package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentrepo/internal/sessions"
)

// events streams committed history events and replays the authorized portion
// after Last-Event-ID. Every event is mapped through the current session set,
// so a restricted token cannot use a runner-provided repo label to escape its
// grant.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	svc := s.Events
	if svc == nil {
		if fallback, ok := s.Sessions.(EventService); ok {
			svc = fallback
		}
	}
	if svc == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	after := int64(0)
	value := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if value == "" {
		value = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
	}
	hasCursor := value != ""
	if hasCursor {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			fail(w, http.StatusBadRequest, "Last-Event-ID 无效")
			return
		}
		after = parsed
	}
	guard, err := s.startStreamAuthorization(r, nil)
	if err != nil {
		fail(w, http.StatusUnauthorized, "登录状态已失效")
		return
	}
	defer guard.Stop()
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	guard.OnRevoke(func() { _ = controller.SetWriteDeadline(time.Now()) })
	output := &streamResponseWriter{ResponseWriter: w, ctx: guard.Context()}
	// Cancellation stops the stream, not an in-flight SQL SELECT on the pinned driver.
	queryCtx := context.WithoutCancel(r.Context())
	repos, limited := s.scope(r)
	if !limited {
		repos = []string{"*"}
	}
	stream, unsubscribe := svc.SubscribeEvents()
	defer unsubscribe()
	if !hasCursor {
		// A first connection establishes a high-water mark and then waits for
		// publications after it. Replaying from zero would make every existing
		// history row look like a new browser refresh event.
		latest, err := svc.LatestEventSeq(queryCtx)
		if err != nil {
			fail(output, http.StatusInternalServerError, "无法读取事件")
			return
		}
		after = latest
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "SSE 不受支持")
		return
	}
	// streaming is set once the SSE preamble is flushed. From that point on the
	// 200 status and text/event-stream media type are committed, so an error
	// must close the stream rather than append a JSON body to it.
	streaming := false
	if r.URL.Query().Get("once") != "1" {
		if !guard.Check() {
			return
		}
		if _, err := fmt.Fprint(output, ": connected\n\n"); err != nil {
			return
		}
		flusher.Flush()
		streaming = true
	}
	writeEvent := func(event sessions.HubEvent) bool {
		if !guard.Check() {
			return false
		}
		allowed, err := svc.AuthorizeEvent(repos, event)
		if err != nil || !allowed {
			return true
		}
		body, err := json.Marshal(event)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(output, "id: %d\nevent: history\ndata: %s\n\n", event.Seq, body); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if hasCursor {
		catchup, err := svc.EventsAfter(queryCtx, repos, after)
		if err != nil {
			if streaming {
				// The stream is already committed; a JSON error body here would
				// corrupt the SSE framing the client is parsing.
				return
			}
			fail(output, http.StatusInternalServerError, "无法读取事件")
			return
		}
		for _, event := range catchup {
			if !emitEvent(after, event, writeEvent, &after) {
				return
			}
		}
	}
	// A one-shot mode is useful to non-streaming API clients and deterministic
	// tests; browsers use the default long-lived stream.
	if r.URL.Query().Get("once") == "1" {
		return
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-guard.Context().Done():
			return
		case event, ok := <-stream:
			if !ok {
				return
			}
			if !guard.Check() {
				return
			}
			if event.Seq == 0 {
				if resource := changeResource(event.EventType); resource != "" {
					if _, err := fmt.Fprintf(output, "event: change\ndata: {\"resource\":%q}\n\n", resource); err != nil {
						return
					}
					flusher.Flush()
				}
				continue
			}
			if event.Seq <= after {
				continue
			}
			if event.Seq > after+1 {
				missing, err := svc.EventsAfter(queryCtx, repos, after)
				if err != nil {
					return
				}
				for _, item := range missing {
					if !emitEvent(after, item, writeEvent, &after) {
						return
					}
				}
			}
			if !emitEvent(after, event, writeEvent, &after) {
				return
			}
		case <-ping.C:
			if !guard.Check() {
				return
			}
			if _, err := fmt.Fprint(output, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// emitEvent is the single sequence gate used by replay and live-gap repair.
// EventsAfter can include the live marker that caused a gap, so advancing the
// cursor here prevents that marker from being written twice.
func emitEvent(after int64, event sessions.HubEvent, write func(sessions.HubEvent) bool, cursor *int64) bool {
	if event.Seq <= after {
		return true
	}
	if !write(event) {
		return false
	}
	*cursor = event.Seq
	return true
}
