package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	Confirm(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error)
	Retry(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error)
	Regenerate(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error)
	Summary(ctx context.Context, caller handoff.Caller, id string) (handoff.SummaryContent, error)
}

// HandoffDeviceService is the Runner-scoped handoff capability. Every method
// takes the authenticated device id; the implementation validates it against
// the source or target device recorded on the handoff.
type HandoffDeviceService interface {
	Assigned(ctx context.Context, deviceID string) ([]handoff.DeviceAssignment, error)
	// Get reads one handoff the device holds a source or target role in. The
	// source device uses terminal status to clean its local cut snapshot.
	Get(ctx context.Context, deviceID, id string) (handoff.Record, error)
	ReportPreflight(ctx context.Context, deviceID, id string, report handoff.PreflightReport) (handoff.Record, error)
	ReportStop(ctx context.Context, deviceID, id string, report handoff.StopReport) (handoff.Record, error)
	UploadSummary(ctx context.Context, deviceID, id string, body []byte) (handoff.SummaryDigest, error)
	ReportSummary(ctx context.Context, deviceID, id string, report handoff.SummaryReport) (handoff.Record, error)
	ReportTarget(ctx context.Context, deviceID, id string, report handoff.TargetReport) (handoff.Record, error)
	// Summary returns the body to the target device only.
	Summary(ctx context.Context, deviceID, id string) (handoff.SummaryContent, error)
}

// isHandoffDevicePath admits Runner device tokens only on the device task feed,
// the per-record read used for local cut cleanup, and the device action path.
// The administrator routes stay outside this predicate.
func isHandoffDevicePath(r *http.Request) bool {
	if r.Method == http.MethodGet {
		if r.URL.Path == "/api/hub/handoffs/assigned" {
			return true
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/api/hub/handoffs/")
		// The target device downloads the summary body; the source device reads
		// a scoped status to decide whether its local cut is terminal. Neither
		// is the administrator per-record read.
		return ok && strings.Count(rest, "/") == 1 &&
			(strings.HasSuffix(rest, "/summary") || strings.HasSuffix(rest, "/status"))
	}
	if r.Method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/hub/handoffs/")
	if !ok || rest == "" {
		return false
	}
	if strings.HasSuffix(rest, "/summary") && strings.Count(rest, "/") == 1 {
		// Device-side summary body upload. The GET on the same path is the
		// target device's scoped read or the administrator preview.
		return true
	}
	return !strings.Contains(rest, "/")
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

// hubHandoff reads one handoff or applies one administrator action: cancel,
// confirm, retry or regenerate. Device tokens are routed to their own actions
// and never reach the administrator branch.
func (s *Server) hubHandoff(w http.ResponseWriter, r *http.Request) {
	if s.Handoffs == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if principal.DeviceID != "" {
		if r.Method != http.MethodPost {
			fail(w, http.StatusForbidden, "设备令牌只能上报交接结果")
			return
		}
		s.hubHandoffDeviceAction(w, r, principal.DeviceID)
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
	var (
		out handoff.Record
		err error
	)
	switch strings.TrimSpace(q.Action) {
	case "cancel":
		out, err = s.Handoffs.Cancel(r.Context(), handoffCaller(r), id)
	case "confirm":
		out, err = s.Handoffs.Confirm(r.Context(), handoffCaller(r), id)
	case "retry":
		out, err = s.Handoffs.Retry(r.Context(), handoffCaller(r), id)
	case "regenerate":
		out, err = s.Handoffs.Regenerate(r.Context(), handoffCaller(r), id)
	default:
		fail(w, http.StatusNotImplemented, "该交接操作尚未实现")
		return
	}
	if err != nil {
		handoffError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, out)
}

// hubHandoffSummary serves the administrator preview (GET) and the source
// device's body upload (POST). The two directions share a path but never a
// principal: a device token cannot read the preview, and an administrator
// cannot upload a source summary.
func (s *Server) hubHandoffSummary(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if r.Method == http.MethodGet {
		principal, _ := auth.PrincipalFrom(r.Context())
		if principal.DeviceID != "" {
			if s.HandoffDevices == nil {
				fail(w, http.StatusNotFound, "接口不存在")
				return
			}
			out, err := s.HandoffDevices.Summary(r.Context(), principal.DeviceID, id)
			if err != nil {
				handoffError(w, err)
				return
			}
			response(w, out)
			return
		}
		if s.Handoffs == nil {
			fail(w, http.StatusNotFound, "接口不存在")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		out, err := s.Handoffs.Summary(r.Context(), handoffCaller(r), id)
		if err != nil {
			handoffError(w, err)
			return
		}
		response(w, out)
		return
	}
	if s.HandoffDevices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	principal, ok := auth.PrincipalFrom(r.Context())
	if !ok || principal.DeviceID == "" {
		fail(w, http.StatusForbidden, "该接口只接受设备令牌")
		return
	}
	var upload struct {
		Body string `json:"body"`
	}
	if !readSummaryBody(w, r, &upload) {
		return
	}
	digest, err := s.HandoffDevices.UploadSummary(r.Context(), principal.DeviceID, id, []byte(upload.Body))
	if err != nil {
		handoffError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, digest)
}

// readSummaryBody accepts a JSON envelope that can be several megabytes
// larger than a normal API request. The service still enforces the strict
// 8 MiB body cap.
func readSummaryBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	return readJSONLimit(w, r, dst, handoff.MaxSummaryBytes*2+1<<20)
}

// readJSONLimit is the shared bounded decoder for the larger handoff bodies.
func readJSONLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		fail(w, http.StatusBadRequest, "请求内容不是有效的 JSON")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		fail(w, http.StatusBadRequest, "请求内容不是有效的 JSON")
		return false
	}
	return true
}

// hubHandoffDeviceStatus returns one handoff to a device that holds a source or
// target role. The source Runner uses the terminal status to clean its local
// cut snapshot; this is deliberately not the administrator per-record read.
func (s *Server) hubHandoffDeviceStatus(w http.ResponseWriter, r *http.Request) {
	if s.HandoffDevices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	out, err := s.HandoffDevices.Get(r.Context(), principal.DeviceID, r.PathValue("id"))
	if err != nil {
		handoffError(w, err)
		return
	}
	response(w, out)
}

// hubHandoffAssigned returns the active handoffs this Runner device has a role
// in. A browser session is refused: this feed is device-only.
func (s *Server) hubHandoffAssigned(w http.ResponseWriter, r *http.Request) {
	if s.HandoffDevices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	principal, ok := auth.PrincipalFrom(r.Context())
	if !ok || principal.DeviceID == "" {
		fail(w, http.StatusForbidden, "该接口只接受设备令牌")
		return
	}
	out, err := s.HandoffDevices.Assigned(r.Context(), principal.DeviceID)
	if err != nil {
		handoffError(w, err)
		return
	}
	response(w, out)
}

// hubHandoffDeviceAction dispatches one Runner report. The device id always
// comes from the authenticated principal, never from the JSON body.
func (s *Server) hubHandoffDeviceAction(w http.ResponseWriter, r *http.Request, deviceID string) {
	if s.HandoffDevices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	var body struct {
		Action string          `json:"action"`
		Report json.RawMessage `json:"report"`
	}
	// A target report repeats the injected message and the first history
	// window, so it can be much larger than an ordinary device report. The
	// service still enforces the summary and history caps.
	if !readJSONLimit(w, r, &body, handoff.MaxSummaryBytes*3+1<<20) {
		return
	}
	id := r.PathValue("id")
	var (
		out handoff.Record
		err error
	)
	switch strings.TrimSpace(body.Action) {
	case "preflight_report":
		var report handoff.PreflightReport
		if json.Unmarshal(body.Report, &report) != nil {
			fail(w, http.StatusBadRequest, "预检结果无效")
			return
		}
		out, err = s.HandoffDevices.ReportPreflight(r.Context(), deviceID, id, report)
	case "stop_report":
		var report handoff.StopReport
		if json.Unmarshal(body.Report, &report) != nil {
			fail(w, http.StatusBadRequest, "停止结果无效")
			return
		}
		out, err = s.HandoffDevices.ReportStop(r.Context(), deviceID, id, report)
	case "summary_report":
		var report handoff.SummaryReport
		if json.Unmarshal(body.Report, &report) != nil {
			fail(w, http.StatusBadRequest, "摘要结果无效")
			return
		}
		out, err = s.HandoffDevices.ReportSummary(r.Context(), deviceID, id, report)
	case "target_report":
		var report handoff.TargetReport
		if json.Unmarshal(body.Report, &report) != nil {
			fail(w, http.StatusBadRequest, "目标会话结果无效")
			return
		}
		out, err = s.HandoffDevices.ReportTarget(r.Context(), deviceID, id, report)
	default:
		fail(w, http.StatusForbidden, "设备令牌只能上报交接结果")
		return
	}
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
	case errors.Is(err, handoff.ErrForbidden), errors.Is(err, handoff.ErrWrongDevice):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, handoff.ErrNotFound), errors.Is(err, handoff.ErrSummaryNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, handoff.ErrSourceNotBound),
		errors.Is(err, handoff.ErrActiveConflict),
		errors.Is(err, handoff.ErrConflict),
		errors.Is(err, handoff.ErrRequestConflict),
		errors.Is(err, handoff.ErrCancelTooLate),
		errors.Is(err, handoff.ErrNotRetryable),
		errors.Is(err, handoff.ErrInvalidTransition):
		// A locked retry is a conflict with the recorded evidence, not a server
		// failure; the message carries the blocked reason.
		fail(w, http.StatusConflict, err.Error())
	default:
		fail(w, http.StatusInternalServerError, "无法处理交接请求")
	}
}
