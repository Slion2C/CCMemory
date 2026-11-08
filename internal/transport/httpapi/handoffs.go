package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"agentrepo/internal/auth"
	"agentrepo/internal/handoff"
)

// HandoffService is the Hub administrator handoff capability. app wires the
// implementation; the HTTP layer never opens storage or a state machine.
type HandoffService interface {
	Create(ctx context.Context, caller handoff.Caller, in handoff.CreateRequest) (handoff.Record, error)
	Get(ctx context.Context, id string) (handoff.Record, error)
	BySource(ctx context.Context, sourceLineageID string) ([]handoff.Record, error)
	Cancel(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error)
}

func handoffCaller(r *http.Request) handoff.Caller {
	p, _ := auth.PrincipalFrom(r.Context())
	if !p.Authenticated {
		return handoff.Caller{}
	}
	return handoff.Caller{Principal: p.ID, DeviceID: p.DeviceID, Admin: p.Admin, Repos: p.AllowedRepos}
}

// hubHandoffs lists handoffs by source lineage or creates one. Both actions
// are administrator-only.
func (s *Server) hubHandoffs(w http.ResponseWriter, r *http.Request) {
	if s.Handoffs == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method == http.MethodGet {
		source := strings.TrimSpace(r.URL.Query().Get("sourceLineageId"))
		if source == "" {
			fail(w, http.StatusBadRequest, "缺少源会话")
			return
		}
		out, err := s.Handoffs.BySource(r.Context(), source)
		if err != nil {
			handoffError(w, err)
			return
		}
		response(w, out)
		return
	}
	var in handoff.CreateRequest
	if !readJSON(w, r, &in) {
		return
	}
	out, err := s.Handoffs.Create(r.Context(), handoffCaller(r), in)
	if err != nil {
		handoffError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, out)
}

// hubHandoff reads one handoff or applies the single implemented action,
// cancel. Confirm, retry and regenerate belong to the later slices.
func (s *Server) hubHandoff(w http.ResponseWriter, r *http.Request) {
	if s.Handoffs == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	if r.Method == http.MethodGet {
		out, err := s.Handoffs.Get(r.Context(), id)
		if err != nil {
			handoffError(w, err)
			return
		}
		response(w, out)
		return
	}
	var q struct {
		Action string `json:"action"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	if strings.TrimSpace(q.Action) != "cancel" {
		fail(w, http.StatusNotImplemented, "该交接操作尚未实现")
		return
	}
	out, err := s.Handoffs.Cancel(r.Context(), handoffCaller(r), id)
	if err != nil {
		handoffError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, out)
}

// handoffError maps domain errors onto stable HTTP outcomes. Invalid input is
// 400, an unbound source or an active/advanced record is 409, and a missing
// record is 404.
func handoffError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, handoff.ErrInvalidRequest):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, handoff.ErrForbidden):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, handoff.ErrNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, handoff.ErrSourceNotBound),
		errors.Is(err, handoff.ErrActiveConflict),
		errors.Is(err, handoff.ErrConflict),
		errors.Is(err, handoff.ErrRequestConflict),
		errors.Is(err, handoff.ErrCancelTooLate),
		errors.Is(err, handoff.ErrInvalidTransition):
		fail(w, http.StatusConflict, err.Error())
	default:
		fail(w, http.StatusInternalServerError, "无法处理交接请求")
	}
}
