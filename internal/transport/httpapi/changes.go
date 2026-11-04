package httpapi

import "agentrepo/internal/sessions"

// Transient invalidations contain no device, repository or session identity.
// Clients re-read through authorized REST endpoints; reconnect always resyncs.
// Seq stays zero so these hints cannot corrupt durable history replay cursors.
func (s *Server) notifyChange(resource string) {
	svc := s.Events
	if svc == nil {
		if fallback, ok := s.Sessions.(EventService); ok {
			svc = fallback
		}
	}
	if svc != nil {
		svc.PublishEvent(sessions.HubEvent{EventType: resource + "_changed"})
	}
}
func changeResource(kind string) string {
	switch kind {
	case "executions_changed":
		return "executions"
	case "devices_changed":
		return "devices"
	case "launches_changed":
		return "launches"
	case "directory_changed":
		return "directory"
	}
	return ""
}
