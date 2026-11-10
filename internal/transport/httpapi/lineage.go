package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"agentrepo/internal/auth"
	"agentrepo/internal/sessions/lineage"
)

// CapabilityNativeAttachmentsV2 is advertised in the protocol snapshot only
// when the Hub's native state engine can read the v2 attachment closure. A
// client that does not see it must expect an explicit rejection of a v2
// manifest, never a silent downgrade.
const CapabilityNativeAttachmentsV2 = "native-attachments/v2"

func protocolCaller(r *http.Request) lineage.Caller {
	p, _ := auth.PrincipalFrom(r.Context())
	if !p.Authenticated {
		return lineage.Caller{}
	}
	return lineage.Caller{Principal: p.ID, DeviceID: p.DeviceID, Admin: p.Admin, Repos: p.AllowedRepos}
}

func (s *Server) protocolSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	out, err := s.Protocol.Snapshot(r.Context(), protocolCaller(r))
	if err != nil {
		protocolError(w, err)
		return
	}
	// These come from this process's actual native state engine, not from the
	// core lineage service, which cannot know what app wired. A v1 engine adds
	// nothing.
	capabilities := s.NativeStateCapabilities
	if len(capabilities) == 0 && s.StateEngine != nil && s.StateEngine.AttachmentsEnabled() {
		capabilities = []string{CapabilityNativeAttachmentsV2}
	}
	for _, capability := range capabilities {
		if !snapshotHasCapability(out.Capabilities, capability) {
			out.Capabilities = append(out.Capabilities, capability)
		}
	}
	response(w, out)
}

func snapshotHasCapability(capabilities []string, want string) bool {
	for _, capability := range capabilities {
		if capability == want {
			return true
		}
	}
	return false
}

func (s *Server) protocolAction(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	counted := &diagnosticCountingBody{ReadCloser: r.Body}
	r.Body = counted
	var q lineage.Request
	if !readJSON(w, r, &q) {
		return
	}
	if q.Action == "live.status.report" && counted.bytes > lineage.MaxLiveStatusBytes {
		fail(w, http.StatusRequestEntityTooLarge, "diagnostic_too_large")
		return
	}
	caller := protocolCaller(r)
	if s.Protocol != nil && q.RecoveryConfirmed && (q.Action == "start.reserve" || q.Action == "init.reserve") && s.Protocol.ApprovedRecovery(r.Context(), caller, q) {
		caller.Admin = true
	}
	result, err := s.Protocol.Apply(r.Context(), caller, q)
	if err != nil {
		protocolError(w, err)
		return
	}
	if result.Event != nil && s.Events != nil {
		s.Events.PublishEvent(*result.Event)
	}
	if q.Action == "observer.register" && result.Authority == "claim" {
		s.notifyChange("executions")
	}
	if q.Action == "observer.release" {
		s.notifyChange("executions")
		s.wakeHubRunners()
	}
	if q.Action == "branch.capture" || q.Action == "fork.create" {
		s.notifyChange("directory")
		s.notifyChange("executions")
	}
	if q.Action == "runtime.replacement.request" || q.Action == "runtime.replacement.confirm" {
		s.notifyChange("devices")
		s.notifyChange("executions")
		if q.Action == "runtime.replacement.confirm" {
			s.wakeHubRunners()
		}
	}
	switch q.Action {
	case "workspace.aborted", "workspace.integration", "workspace.bind", "worktree.report", "checkpoint.discarded", "checkpoint.audit", "checkpoint.progress", "checkpoint.put", "init.reserve", "init.bind_copy", "init.stop", "start.reserve", "lease.upgrade", "lease.activate", "start_failed", "run.fail", "run.stop", "stop.evidence", "archive.stale", "runtime.register", "runtime.release":
		s.notifyChange("executions")
	}
	response(w, result)
}

func (s *Server) protocolState(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	result, err := s.Protocol.Get(r.Context(), protocolCaller(r), r.PathValue("id"))
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, result)
}

func protocolError(w http.ResponseWriter, err error) {
	status := http.StatusConflict
	code := "protocol_conflict"
	switch {
	case errors.Is(err, lineage.ErrFenced):
		w.Header().Set("X-AgentRepo-Fenced", "stop")
		code = lineage.ErrFenced.Error()
	case errors.Is(err, lineage.ErrMissing), errors.Is(err, lineage.ErrForbidden):
		// Identical responses prevent probing another repository's identities.
		status, code = http.StatusNotFound, "protocol_not_found"
	case errors.Is(err, lineage.ErrCheckpointLag):
		code = lineage.ErrCheckpointLag.Error()
	case errors.Is(err, lineage.ErrCheckpointUnverified):
		code = lineage.ErrCheckpointUnverified.Error()
	case errors.Is(err, lineage.ErrRecoveryConfirmation):
		code = lineage.ErrRecoveryConfirmation.Error()
	case errors.Is(err, lineage.ErrUnsupported):
		status, code = http.StatusNotImplemented, lineage.ErrUnsupported.Error()
	case errors.Is(err, lineage.ErrTransportPolicy):
		code = lineage.ErrTransportPolicy.Error()
	case errors.Is(err, lineage.ErrRemoteControl):
		// Transient: a remote-only controller is attached. The Runner keeps its
		// pending work and retries once that controller detaches.
		code = lineage.ErrRemoteControl.Error()
	case errors.Is(err, lineage.ErrConflict):
	default:
		status, code = http.StatusInternalServerError, "protocol_storage_error"
	}
	fail(w, status, code)
}

// protocolLiveItems pages projection or delta items. Each page names its
// authority, so a live view is never mistaken for canonical /history.
func (s *Server) protocolLiveItems(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	kind := r.PathValue("kind")
	if kind != lineage.KindProjection && kind != lineage.KindDelta {
		fail(w, http.StatusBadRequest, "invalid_live_kind")
		return
	}
	after, limit, ok := livePaging(w, r, 128)
	if !ok {
		return
	}
	page, err := s.Protocol.LiveItems(r.Context(), protocolCaller(r), r.PathValue("id"), kind, after, int(limit))
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, page)
}

func (s *Server) protocolLiveSearch(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	_, limit, ok := livePaging(w, r, 32)
	if !ok {
		return
	}
	out, err := s.Protocol.LiveSearch(r.Context(), protocolCaller(r), r.PathValue("id"), r.URL.Query().Get("q"), int(limit))
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, out)
}

// livePaging reads after and limit. Out-of-range values are rejected by the
// service, so this only parses the numbers.
// protocolConversation returns one projection window read from the tail. The
// conversation view opens on the newest records instead of paging forward from
// the oldest one, and `before` pages strictly older history.
func (s *Server) protocolConversation(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	before := int64(0)
	if raw := r.URL.Query().Get("before"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			fail(w, http.StatusBadRequest, "invalid_conversation_cursor")
			return
		}
		before = parsed
	}
	limit := int64(128)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid_live_limit")
			return
		}
		limit = parsed
	}
	page, err := s.Protocol.Conversation(r.Context(), protocolCaller(r), r.PathValue("id"), before, int(limit))
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, page)
}

func livePaging(w http.ResponseWriter, r *http.Request, defaultLimit int64) (int64, int64, bool) {
	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		var err error
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid_live_cursor")
			return 0, 0, false
		}
	}
	limit := defaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid_live_limit")
			return 0, 0, false
		}
	}
	return after, limit, true
}

func (s *Server) protocolHistory(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		var err error
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fail(w, 400, "invalid_history_cursor")
			return
		}
	}
	page, err := s.Protocol.History(r.Context(), protocolCaller(r), r.PathValue("id"), after, 128)
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, page)
}
