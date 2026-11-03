package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"agentrepo/internal/auth"
	"agentrepo/internal/sessions"
)

func isExecutionPath(path string) bool {
	return path == "/api/hub/executions" || strings.HasPrefix(path, "/api/hub/executions/")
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
		case "permit", "running", "stopped", "control":
		default:
			fail(w, 403, "无权访问")
			return
		}
	} else if _, ok := s.requireAdmin(w, r); !ok {
		return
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
	if p.DeviceID == "" {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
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
	out := []sessions.Execution{}
	for _, e := range all {
		if executionVisible(e, p, scope) {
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
	for _, item := range sessions.FilterSessions(items, p.AllowedRepos) {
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

func executionVisible(e sessions.Execution, p auth.AuthPrincipal, scope map[string]bool) bool {
	if p.Admin {
		return true
	}
	allowed := func(r sessions.Run) bool { return r.DeviceID == p.DeviceID && (scope == nil || scope[r.NativeKey]) }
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
	check := func(hash string) error {
		ref, err := s.Blobs.AuthorizedRef(r.Context(), hash, caller)
		if err != nil {
			return err
		}
		if ref.OwnerDeviceID != run.DeviceID || ref.SessionKey != "device:"+run.DeviceID+":"+run.NativeKey {
			return sessions.ErrExecutionConflict
		}
		verified, err := s.Blobs.VerifyObject(r.Context(), hash)
		if err != nil {
			return err
		}
		if !verified.OK {
			return sessions.ErrExecutionConflict
		}
		return nil
	}
	if err = check(q.Evidence.ManifestSHA256); err != nil {
		return err
	}
	f, _, err := s.Blobs.OpenObject(r.Context(), q.Evidence.ManifestSHA256)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4<<20))
	f.Close()
	if err != nil {
		return err
	}
	m, err := s.StateEngine.ReadManifest(raw)
	if err != nil {
		return err
	}
	if m.SessionKey != run.NativeKey {
		return sessions.ErrExecutionConflict
	}
	adapter, _ := s.StateEngine.For(m.Agent)
	for _, file := range m.Files {
		if err = check(file.SHA256); err != nil {
			return err
		}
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
