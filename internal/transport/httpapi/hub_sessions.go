package httpapi

import (
	"net/http"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func (s *Server) hubSessions(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	c := protocolCaller(r)
	if r.Method == "GET" {
		out, err := s.Protocol.Sessions(r.Context(), c)
		if err != nil {
			protocolError(w, err)
			return
		}
		response(w, out)
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Agent     string `json:"agent"`
		ProjectID string `json:"projectId"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	out, err := s.Protocol.CreateSession(r.Context(), c, q.ID, q.Title, q.Agent, q.ProjectID)
	if err != nil {
		protocolError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, out)
}

func (s *Server) hubSessionDelete(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if err := s.Protocol.DeleteSession(r.Context(), protocolCaller(r), r.PathValue("id")); err != nil {
		protocolError(w, err)
		return
	}
	s.wakeHubRunners()
	s.notifyChange("directory")
	s.notifyChange("executions")
	response(w, map[string]bool{"ok": true})
}

func (s *Server) hubSessionCommand(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q struct {
		Action            string `json:"action"`
		BranchID          string `json:"branchId"`
		WorkspaceID       string `json:"workspaceId"`
		WorkspaceMode     string `json:"workspaceMode"`
		SourceRunID       string `json:"sourceRunId"`
		DeviceID          string `json:"deviceId"`
		RequestID         string `json:"requestId"`
		RunID             string `json:"runId,omitempty"`
		CheckpointID      string `json:"checkpointId,omitempty"`
		CreateWorkspace   bool   `json:"createWorkspace"`
		WorkspacePath     string `json:"workspacePath"`
		RecoveryConfirmed bool   `json:"recoveryConfirmed"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	c := protocolCaller(r)
	id := r.PathValue("id")
	switch q.Action {
	case "branch_promote", "branch_discard", "branch_checkpoint":
		action := map[string]string{"branch_promote": "promote", "branch_discard": "discard", "branch_checkpoint": "checkpoint"}[q.Action]
		if err := s.Protocol.ResolveBranch(r.Context(), c, id, q.BranchID, action); err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("directory")
		s.notifyChange("executions")
		response(w, map[string]string{"id": q.BranchID})
		return
	case "abort_merge":
		if err := s.Protocol.RequestIntegrationAbort(r.Context(), c, id, q.RunID); err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, map[string]bool{"ok": true})
		return
	case "fork":
		out, err := s.Protocol.ForkSession(r.Context(), c, id, q.RequestID, q.CheckpointID)
		if err != nil {
			protocolError(w, err)
			return
		}
		s.notifyChange("directory")
		response(w, out)
		return
	case "stop":
		if err := s.Protocol.StopSession(r.Context(), c, id); err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, map[string]bool{"ok": true})
		return
	case "retry_restore":
		if err := s.Protocol.RetryWorkspaceStart(r.Context(), c, id, q.RunID); err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, map[string]bool{"ok": true})
		return
	case "cleanup_worktree", "discard_worktree":
		if err := s.Protocol.RequestWorktreeCleanup(r.Context(), c, id, q.RunID, q.Action == "discard_worktree"); err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, map[string]bool{"ok": true})
		return
	case "discard_checkpoint":
		if err := s.Protocol.DiscardWorkspace(r.Context(), c, id, q.CheckpointID); err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, map[string]bool{"ok": true})
		return
	case "snapshot_consent":
		if err := s.Protocol.GrantSnapshotConsent(r.Context(), c, id, q.DeviceID, q.WorkspacePath); err != nil {
			protocolError(w, err)
			return
		}
		response(w, map[string]bool{"ok": true})
		return
	case "checkpoint":
		out, err := s.Protocol.RequestCheckpoint(r.Context(), c, id, q.RequestID, q.DeviceID)
		if err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, out)
		return
	case "sync":
		out, err := s.Protocol.RequestSync(r.Context(), c, id, q.RequestID)
		if err != nil {
			protocolError(w, err)
			return
		}
		s.wakeHubRunners()
		s.notifyChange("executions")
		response(w, out)
		return
	case "start":
	default:
		fail(w, 400, "操作无效")
		return
	}
	session, err := s.Protocol.Session(r.Context(), c, id)
	if err != nil {
		protocolError(w, err)
		return
	}
	ds, err := s.Devices.List(r.Context())
	if err != nil {
		protocolError(w, err)
		return
	}
	online := false
	expectedRuntime := ""
	for _, d := range ds {
		if d.ID != q.DeviceID || !d.Online || d.RevokedAt != nil {
			continue
		}
		scope := false
		for _, grant := range d.AllowedRepos {
			if grant == "*" || grant == session.State.RepoKey {
				scope = true
			}
		}
		if !scope {
			fail(w, 409, "目标 Runner 未获该会话范围的授权")
			return
		}
		if d.OS != "windows" && d.OS != "linux" {
			fail(w, 409, "目标 Runner 暂不支持受管执行")
			return
		}
		available := false
		if !d.Capabilities.WorkspaceIntegration {
			fail(w, 409, "目标 Runner 需要升级后才能执行项目工作区合并")
			return
		}
		for _, agent := range d.Capabilities.Agents {
			if agent.Name == session.Agent && agent.Available {
				available = true
			}
		}
		if !available {
			fail(w, 409, "目标 Runner 尚未安装或无法启动该 Agent")
			return
		}
		online = true
		expectedRuntime = d.RuntimeID
	}
	if !online {
		fail(w, 409, "目标 Runner 不在线")
		return
	}
	out, err := s.Protocol.StartInWorkspace(r.Context(), c, id, q.DeviceID, q.RequestID, q.RecoveryConfirmed, expectedRuntime, q.WorkspacePath, q.CreateWorkspace, lineage.WorkspaceSelection{ID: q.WorkspaceID, Mode: q.WorkspaceMode, SourceRunID: q.SourceRunID})
	if err != nil {
		protocolError(w, err)
		return
	}
	s.wakeHubRunners()
	s.notifyChange("executions")
	response(w, out)
}

func (s *Server) hubCandidates(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	c := protocolCaller(r)
	device := r.URL.Query().Get("deviceId")
	var in []lineage.Listening
	var expected []lineage.Runtime
	if r.Method == "POST" {
		device = c.DeviceID
		if device == "" {
			fail(w, 403, "需要设备凭据")
			return
		}
		var payload struct {
			Runtime    lineage.Runtime     `json:"runtime"`
			Candidates []lineage.Listening `json:"candidates"`
		}
		if !readJSON(w, r, &payload) {
			return
		}
		in = payload.Candidates
		expected = append(expected, payload.Runtime)
	}
	out, err := s.Protocol.Inventory(r.Context(), c, device, in, r.Method == "POST", expected...)
	if err != nil {
		protocolError(w, err)
		return
	}
	if r.Method == "POST" {
		s.notifyChange("directory")
	}
	response(w, out)
}

// hubScan requests discovery asynchronously. Reading cached candidates and
// execution wakeups never send this command.
func (s *Server) hubScan(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q struct {
		DeviceID string `json:"deviceId"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	scanner, ok := s.Devices.(interface{ RequestScan(string) })
	if !ok {
		fail(w, 501, "Runner 目录扫描不可用")
		return
	}
	if q.DeviceID != "" {
		ds, err := s.Devices.List(r.Context())
		if err != nil {
			writeHubError(w, err)
			return
		}
		online := false
		for _, d := range ds {
			if d.ID == q.DeviceID && d.Online && d.RevokedAt == nil {
				online = true
				break
			}
		}
		if !online {
			fail(w, 409, "目标 Runner 不在线")
			return
		}
	}
	scanner.RequestScan(q.DeviceID)
	response(w, map[string]bool{"requested": true})
}

func (s *Server) hubListening(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	var q struct {
		DeviceID string `json:"deviceId"`
		ID       string `json:"id"`
		Selected bool   `json:"selected"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	out, err := s.Protocol.SelectListening(r.Context(), protocolCaller(r), q.DeviceID, q.ID, q.Selected)
	if err != nil {
		protocolError(w, err)
		return
	}
	s.wakeHubRunners()
	s.notifyChange("directory")
	s.notifyChange("executions")
	response(w, out)
}

func (s *Server) hubSessionPackage(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	state, err := s.Protocol.Get(r.Context(), protocolCaller(r), r.PathValue("id"))
	if err != nil {
		protocolError(w, err)
		return
	}
	sha := r.PathValue("sha")
	if !sessionObjectAllowed(state, sha) {
		fail(w, 404, "文件不存在")
		return
	}
	if s.Blobs == nil {
		fail(w, 404, "接口不存在")
		return
	}
	f, _, err := s.Blobs.OpenObject(r.Context(), sha)
	if err != nil {
		fail(w, 404, "文件不存在")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	s.serveAuthenticatedContent(w, r, sha, time.Time{}, f, func() { _ = f.Close() })
}

func (s *Server) wakeHubRunners() {
	if d, ok := s.Devices.(interface{ BroadcastRefresh() }); ok {
		d.BroadcastRefresh()
	}
}

// sessionObjectAllowed reports whether a checkpoint of the session names the digest. A
// checkpoint names its manifest, its objects, and, when it carries a code binding, the code
// manifest and bundle. Nothing else is served from a session's objects.
func sessionObjectAllowed(state lineage.State, sha string) bool {
	for _, cp := range state.Checkpoints {
		if cp.Manifest == sha {
			return true
		}
		for _, o := range cp.Objects {
			if o == sha {
				return true
			}
		}
		if cp.Code != nil && (cp.Code.ManifestSHA256 == sha || cp.Code.BundleSHA256 == sha) {
			return true
		}
	}
	return false
}
