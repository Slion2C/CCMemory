package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	auth "agentrepo/internal/auth"
	"agentrepo/internal/sessions"
)

// ApprovalService is the approval capability the handlers consume. The SQLite
// store implements it directly; tests supply their own.
type ApprovalService interface {
	PutApproval(context.Context, sessions.ApprovalRequest, time.Time) (sessions.ApprovalRequest, error)
	Approval(context.Context, string) (sessions.ApprovalRequest, error)
	Approvals(context.Context, string, int) ([]sessions.ApprovalRequest, error)
	DecideApproval(context.Context, string, int64, string, string, time.Time) (sessions.ApprovalRequest, error)
	ConfirmApproval(context.Context, string, string, bool, string, time.Time) (sessions.ApprovalRequest, error)
	// ExpireApprovals moves expired pending prompts to their terminal state, so a
	// phone stops showing them as still waiting.
	ExpireApprovals(context.Context, time.Time) error
}

const maxApprovalBody = 96 << 10

// approvalError maps storage answers to fixed status codes. No prompt text, path
// or token is echoed.
func approvalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sessions.ErrApprovalInvalid):
		fail(w, http.StatusBadRequest, "审批请求无效")
	case errors.Is(err, sessions.ErrApprovalForbidden):
		fail(w, http.StatusForbidden, "没有审批权限")
	case errors.Is(err, sessions.ErrApprovalExpired):
		fail(w, http.StatusGone, "审批已过期")
	case errors.Is(err, sessions.ErrApprovalMissing):
		fail(w, http.StatusNotFound, "审批不存在")
	case errors.Is(err, sessions.ErrApprovalConflict):
		fail(w, http.StatusConflict, "审批状态已变化")
	default:
		fail(w, http.StatusInternalServerError, "审批处理失败")
	}
}

// approvalCaller reads the authenticated principal and the execution view. Both
// the owning Runner and an authenticated browser reach this point; the caller's
// kind decides which actions it may take.
func (s *Server) approvalCaller(w http.ResponseWriter, r *http.Request, key string) (sessions.ExecutionView, auth.AuthPrincipal, bool) {
	if s.Approvals == nil || s.Executions == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return sessions.ExecutionView{}, auth.AuthPrincipal{}, false
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	e, err := s.Executions.Get(r.Context(), key)
	if err != nil {
		executionError(w, err)
		return sessions.ExecutionView{}, auth.AuthPrincipal{}, false
	}
	return e, principal, true
}

func decodeApprovalBody(w http.ResponseWriter, r *http.Request, out any) bool {
	body := http.MaxBytesReader(w, r.Body, maxApprovalBody)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		fail(w, http.StatusBadRequest, "审批请求格式无效")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, "审批请求格式无效")
		return false
	}
	return true
}

// approvalCreate stores one prompt uploaded by the owning Runner. The device
// identity and the Run fence come from the authenticated request, never the body.
func (s *Server) approvalCreate(w http.ResponseWriter, r *http.Request) {
	e, principal, ok := s.approvalCaller(w, r, r.PathValue("key"))
	if !ok {
		return
	}
	if principal.DeviceID == "" {
		fail(w, http.StatusForbidden, "需要执行设备凭据")
		return
	}
	run := e.Runs[e.CurrentRun]
	if run.DeviceID != principal.DeviceID || (run.State != "initializing" && run.State != sessions.RunRunning && run.State != sessions.RunStarting) {
		fail(w, http.StatusForbidden, "运行不存在或已结束")
		return
	}
	var request sessions.ApprovalRequest
	if !decodeApprovalBody(w, r, &request) {
		return
	}
	request.SessionKey = e.Key
	request.RunID = run.ID
	request.DeviceID = run.DeviceID
	request.RuntimeID = run.RuntimeID
	request.State, request.Decision, request.DecidedBy = "", "", ""
	request.DecidedAt, request.ConfirmedAt, request.CreatedAt = nil, nil, time.Time{}
	request.Digest = ""
	if request.ExpiresAt.IsZero() {
		request.ExpiresAt = time.Now().UTC().Add(sessions.ApprovalLifetime)
	}
	stored, err := s.Approvals.PutApproval(r.Context(), request, time.Now().UTC())
	if err != nil {
		approvalError(w, err)
		return
	}
	response(w, stored)
}

// approvalList returns the session's prompts to its Runtime or to an authorized
// browser. A device token never sees another session.
func (s *Server) approvalList(w http.ResponseWriter, r *http.Request) {
	e, principal, ok := s.approvalCaller(w, r, r.PathValue("key"))
	if !ok {
		return
	}
	// A device token may only read the prompts of the Run it owns. The execution
	// view is keyed by lineage id alone, so without this check any paired device
	// could read another repository's command text and file paths.
	if principal.DeviceID != "" {
		if e.Runs[e.CurrentRun].DeviceID != principal.DeviceID {
			denyRepo(w)
			return
		}
	} else if !s.remoteAllowed(e, principal) {
		denyRepo(w)
		return
	}
	// Sweep lazily: a prompt that is past its deadline must stop appearing as
	// pending, and an unswept row would keep counting against the per-Run cap.
	now := time.Now().UTC()
	if err := s.Approvals.ExpireApprovals(r.Context(), now); err != nil {
		approvalError(w, err)
		return
	}
	list, err := s.Approvals.Approvals(r.Context(), e.Key, 50)
	if err != nil {
		approvalError(w, err)
		return
	}
	if list == nil {
		list = []sessions.ApprovalRequest{}
	}
	response(w, map[string]any{"approvals": list})
}

// approvalDecision records one human answer. The owning device may not answer its
// own prompt, and the body binds the answer to the exact revision and digest.
func (s *Server) approvalDecision(w http.ResponseWriter, r *http.Request) {
	e, principal, ok := s.approvalCaller(w, r, r.PathValue("key"))
	if !ok {
		return
	}
	if principal.DeviceID != "" {
		fail(w, http.StatusForbidden, "执行设备不能批准自己的请求")
		return
	}
	if !s.remoteAllowed(e, principal) {
		denyRepo(w)
		return
	}
	var body struct {
		Revision int64  `json:"revision"`
		Decision string `json:"decision"`
		Digest   string `json:"digest"`
	}
	if !decodeApprovalBody(w, r, &body) {
		return
	}
	request, err := s.Approvals.Approval(r.Context(), r.PathValue("id"))
	if err != nil {
		approvalError(w, err)
		return
	}
	// The session in the path must own the prompt, so a valid id cannot be
	// answered through another session's route.
	if request.SessionKey != e.Key {
		fail(w, http.StatusNotFound, "审批不存在")
		return
	}
	if body.Digest != "" && body.Digest != request.Digest {
		fail(w, http.StatusConflict, "审批内容已变化，请重新查看")
		return
	}
	by := principal.ID
	if by == "" {
		by = "admin"
	}
	decided, err := s.Approvals.DecideApproval(r.Context(), request.ID, body.Revision, body.Decision, by, time.Now().UTC())
	if err != nil {
		approvalError(w, err)
		return
	}
	response(w, decided)
}

// approvalConfirm records what the Agent did with a decision. Only the owning
// Runner may confirm, so a phone cannot claim its own answer took effect.
func (s *Server) approvalConfirm(w http.ResponseWriter, r *http.Request) {
	e, principal, ok := s.approvalCaller(w, r, r.PathValue("key"))
	if !ok {
		return
	}
	if principal.DeviceID == "" {
		fail(w, http.StatusForbidden, "需要执行设备凭据")
		return
	}
	run := e.Runs[e.CurrentRun]
	if run.DeviceID != principal.DeviceID {
		fail(w, http.StatusForbidden, "运行不存在或已结束")
		return
	}
	var body struct {
		Decision  string `json:"decision"`
		Consumed  bool   `json:"consumed"`
		ErrorCode string `json:"errorCode"`
	}
	if !decodeApprovalBody(w, r, &body) {
		return
	}
	request, err := s.Approvals.Approval(r.Context(), r.PathValue("id"))
	if err != nil {
		approvalError(w, err)
		return
	}
	if request.SessionKey != e.Key || request.RunID != run.ID {
		fail(w, http.StatusNotFound, "审批不存在")
		return
	}
	confirmed, err := s.Approvals.ConfirmApproval(r.Context(), request.ID, body.Decision, body.Consumed, body.ErrorCode, time.Now().UTC())
	if err != nil {
		approvalError(w, err)
		return
	}
	response(w, confirmed)
}
