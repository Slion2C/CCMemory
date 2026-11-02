package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/service/hub"
)

// events streams committed history events and replays the authorized portion
// after Last-Event-ID. Every event is mapped through the current session set,
// so a restricted token cannot use a runner-provided repo label to escape its
// grant.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.Hub.(*hub.Service)
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	after := int64(0)
	value := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if value == "" {
		value = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
	}
	if value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			fail(w, http.StatusBadRequest, "Last-Event-ID 无效")
			return
		}
		after = parsed
	}
	repos, limited := s.scope(r)
	if !limited {
		repos = []string{"*"}
	}
	stream, unsubscribe := svc.SubscribeEvents()
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "SSE 不受支持")
		return
	}
	writeEvent := func(event model.HubEvent) bool {
		allowed, err := svc.AuthorizeEvent(repos, event)
		if err != nil || !allowed {
			return true
		}
		body, err := json.Marshal(event)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: history\ndata: %s\n\n", event.Seq, body); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	catchup, err := svc.EventsAfter(r.Context(), repos, after)
	if err != nil {
		fail(w, http.StatusInternalServerError, "无法读取事件")
		return
	}
	for _, event := range catchup {
		if event.Seq > after && !writeEvent(event) {
			return
		}
		if event.Seq > after {
			after = event.Seq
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
		case <-r.Context().Done():
			return
		case event, ok := <-stream:
			if !ok {
				return
			}
			if event.Seq <= after {
				continue
			}
			if event.Seq > after+1 {
				missing, err := svc.EventsAfter(r.Context(), repos, after)
				if err != nil {
					return
				}
				for _, item := range missing {
					if item.Seq <= after {
						continue
					}
					if !writeEvent(item) {
						return
					}
					after = item.Seq
				}
			}
			if !writeEvent(event) {
				return
			}
			after = event.Seq
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
