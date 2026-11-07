package httpapi

import (
	"errors"
	"net/http"
	"strings"

	"agentrepo/internal/access"
	"agentrepo/internal/auth"
	"agentrepo/internal/sessions"
)

func isExecutionPath(path string) bool {
	if strings.HasPrefix(path, "/api/hub/projects") {
		return true
	}
	return path == "/api/hub/executions" || strings.HasPrefix(path, "/api/hub/executions/") || strings.HasPrefix(path, "/api/hub/protocol/") || strings.HasPrefix(path, "/api/hub/sessions/") || strings.HasPrefix(path, "/api/hub/candidates") || strings.HasPrefix(path, "/api/hub/listening")
}

func (s *Server) execution(w http.ResponseWriter, r *http.Request) {
	if s.Executions == nil {
		fail(w, 404, "接口不存在")
		return
	}
	var q sessions.ExecutionRequest
	if !readJSON(w, r, &q) {
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if principal.DeviceID != "" {
		if q.Claim.DeviceID != principal.DeviceID {
			fail(w, 403, "无权访问")
			return
		}
		scope, err := s.executionScope(principal)
		if err != nil {
			executionError(w, err)
			return
		}
		if scope != nil {
			e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
			if err != nil || !executionVisible(e, principal, scope) {
				denyRepo(w)
				return
			}
		}
		devices, err := s.Devices.List(r.Context())
		if err != nil {
			executionError(w, err)
			return
		}
		current := false
		for _, d := range devices {
			if d.ID == principal.DeviceID && d.RuntimeID == q.Claim.RuntimeID && d.RevokedAt == nil && d.Online {
				current = true
			}
		}
		if !current {
			executionError(w, sessions.ErrExecutionFenced)
			return
		}
		switch q.Action {
		case "permit", "running", "stopped", "control", "transfer_report", "reserve_input", "ack_input", "start_failed", "stop_blocked":
		default:
			fail(w, 403, "无权访问")
			return
		}
	} else if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if (q.Action == "transfer_report" || q.Action == "start_failed" || q.Action == "stop_blocked") && principal.DeviceID == "" {
		fail(w, 403, "预检结果必须由对应 Runner 提交")
		return
	}
	if s.Protocol != nil && q.Action == "start" && principal.Admin {
		if err := s.Protocol.ImportLegacy(r.Context(), protocolCaller(r), q.Run.DeviceID, q.Run.NativeKey, r.PathValue("key")); err != nil {
			protocolError(w, err)
			return
		}
		intent, err := s.Protocol.RequestStart(r.Context(), protocolCaller(r), r.PathValue("key"), q.Run.DeviceID, q.Run.ID, false, q.Run.RuntimeID)
		if err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		run := q.Run
		run.RuntimeID = intent.Runtime.ID
		run.State = "pending"
		response(w, sessions.ExecutionView{Key: r.PathValue("key"), CurrentRun: run.ID, Runs: map[string]sessions.RunView{run.ID: run}})
		return
	}
	if q.Action == "prepare" || q.Action == "retry" {
		current, err := s.Executions.Get(r.Context(), r.PathValue("key"))
		if err != nil {
			executionError(w, err)
			return
		}
		target := q.Run
		if q.Action == "retry" && current.Transfer != nil {
			target = current.Transfer.Target
		}
		ds, err := s.Devices.List(r.Context())
		if err != nil {
			executionError(w, err)
			return
		}
		online := false
		for _, d := range ds {
			if d.ID == target.DeviceID && (q.Action == "retry" || d.RuntimeID == target.RuntimeID) && d.Online && d.RevokedAt == nil {
				online = true
				if q.Action == "retry" {
					q.Run.RuntimeID = d.RuntimeID
					q.Run.DeviceID = target.DeviceID
					q.Run.NativeKey = target.NativeKey
				}
			}
		}
		if !online {
			fail(w, 409, "目标设备不在线或 Runner 已重启，请重新选择目标")
			return
		}
	}
	if q.Action == "transfer_report" && q.Report != nil && q.Report.Phase == "source" && q.Report.Error == "" {
		e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
		if err != nil {
			executionError(w, err)
			return
		}
		if e.Transfer == nil || q.Claim != e.Transfer.Source.Claim(e.Key) {
			executionError(w, sessions.ErrExecutionFenced)
			return
		}
		if _, err = s.transferManifest(r.Context(), e.Transfer.Source, q.Report.ManifestSHA); err != nil {
			executionError(w, err)
			return
		}
	}
	if q.Action == "handoff" || q.Action == "activate" {
		if e, err := s.Executions.Get(r.Context(), r.PathValue("key")); err == nil && e.Transfer != nil {
			fail(w, 409, "请通过接力流程推进，不能跳过预检与导入")
			return
		}
	}
	if q.Action == "stopped" {
		if principal.DeviceID == "" {
			fail(w, 403, "停止证据必须由源 Runner 提交")
			return
		}
		if err := s.verifyStop(r, q); err != nil {
			executionError(w, err)
			return
		}
	}
	e, err := s.Executions.Apply(r.Context(), r.PathValue("key"), q)
	if err != nil {
		executionError(w, err)
		return
	}
	s.notifyChange("executions")
	response(w, e)
}

func executionError(w http.ResponseWriter, err error) {
	if errors.Is(err, sessions.ErrExecutionFenced) {
		w.Header().Set("X-AgentRepo-Fenced", "stop")
	}
	if errors.Is(err, sessions.ErrExecutionMissing) {
		fail(w, 404, err.Error())
		return
	}
	fail(w, http.StatusConflict, err.Error())
}

func (s *Server) listExecutions(w http.ResponseWriter, r *http.Request) {
	if s.Executions == nil {
		fail(w, 404, "接口不存在")
		return
	}
	p, _ := auth.PrincipalFrom(r.Context())
	if !p.Authenticated {
		fail(w, 401, "未登录")
		return
	}
	all, err := s.Executions.List(r.Context())
	if err != nil {
		executionError(w, err)
		return
	}
	scope, err := s.executionScope(p)
	if err != nil {
		executionError(w, err)
		return
	}
	out := []sessions.ExecutionView{}
	for _, e := range all {
		if (p.DeviceID == "" && s.remoteAllowed(e, p)) || (p.DeviceID != "" && executionVisible(e, p, scope)) {
			out = append(out, e)
		}
	}
	response(w, out)
}

func (s *Server) executionScope(p auth.AuthPrincipal) (map[string]bool, error) {
	if p.Admin || auth.FullAccess(p.AllowedRepos) {
		return nil, nil
	}
	items, _, err := s.directory().List()
	if err != nil {
		return nil, err
	}
	scope := map[string]bool{}
	for _, item := range access.FilterSessions(items, p.AllowedRepos) {
		if item.RepoKey != "" {
			scope["repo:"+item.RepoKey] = true
		}
		if item.DeviceID == p.DeviceID {
			key := item.SyncKey
			if key == "" {
				key = strings.TrimPrefix(item.Key, "device:"+p.DeviceID+":")
			}
			scope[key] = true
		}
	}
	return scope, nil
}

func executionVisible(e sessions.ExecutionView, p auth.AuthPrincipal, scope map[string]bool) bool {
	if p.Admin {
		return true
	}
	allowed := func(r sessions.RunView) bool { return r.DeviceID == p.DeviceID && (scope == nil || scope[r.NativeKey]) }
	for _, r := range e.Runs {
		if allowed(r) {
			return true
		}
	}
	for _, h := range e.Handoffs {
		if allowed(h.Target) {
			return true
		}
	}
	if e.Transfer != nil && e.Transfer.Target.DeviceID == p.DeviceID && (scope == nil || allowed(e.Transfer.Target) || scope["repo:"+e.Transfer.SourceWorkspace.RepoKey]) {
		return true
	}
	return false
}

func (s *Server) verifyStop(r *http.Request, q sessions.ExecutionRequest) error {
	if q.Evidence == nil || s.Blobs == nil || s.StateEngine == nil {
		return sessions.ErrExecutionConflict
	}
	e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
	if err != nil {
		return err
	}
	run := e.Runs[e.CurrentRun]
	if q.Claim != run.Claim(e.Key) {
		return sessions.ErrExecutionFenced
	}
	caller, ok, err := s.blobCaller(r)
	if err != nil {
		return err
	}
	if !ok {
		return sessions.ErrExecutionFenced
	}
	m, err := s.verifyNativeManifest(r.Context(), run, q.Evidence.ManifestSHA256, caller)
	if err != nil {
		return err
	}
	adapter, _ := s.StateEngine.For(m.Agent)
	for _, file := range m.Files {
		if file.Kind == adapter.MainKind() {
			f, obj, err := s.Blobs.OpenObject(r.Context(), file.SHA256)
			if err != nil {
				return err
			}
			f.Close()
			if obj.Size != q.Evidence.HistoryOffset {
				return sessions.ErrExecutionConflict
			}
		}
	}
	return nil
}
