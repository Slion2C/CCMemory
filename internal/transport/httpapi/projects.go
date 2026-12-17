package httpapi

import (
	"agentrepo/internal/sessions/lineage"
	"net/http"
)

func (s *Server) hubProjects(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	out, err := s.Protocol.Projects(r.Context(), protocolCaller(r))
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, out)
}
func (s *Server) hubWorkspaceCommand(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q lineage.WorkspaceCommand
	if !readJSON(w, r, &q) {
		return
	}
	if err := s.Protocol.ChangeWorkspace(r.Context(), protocolCaller(r), q); err != nil {
		protocolError(w, err)
		return
	}
	s.wakeHubRunners()
	s.notifyChange("directory")
	response(w, map[string]bool{"ok": true})
}
func (s *Server) hubWorkspaceObservations(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	var q struct {
		Runtime    lineage.Runtime            `json:"runtime"`
		Workspaces []lineage.ProjectWorkspace `json:"workspaces"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	if err := s.Protocol.ReportWorkspaces(r.Context(), protocolCaller(r), q.Runtime, q.Workspaces); err != nil {
		protocolError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, map[string]bool{"ok": true})
}

func (s *Server) hubProjectCreate(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q struct {
		Name     string `json:"name"`
		DeviceID string `json:"deviceId"`
		Path     string `json:"path"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	p, err := s.Protocol.CreateProject(r.Context(), protocolCaller(r), q.Name, q.DeviceID, q.Path)
	if err != nil {
		protocolError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, p)
}

func (s *Server) hubProjectRename(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	if err := s.Protocol.RenameProject(r.Context(), protocolCaller(r), r.PathValue("id"), q.Name); err != nil {
		protocolError(w, err)
		return
	}
	s.notifyChange("directory")
	response(w, map[string]bool{"ok": true})
}

func (s *Server) hubProjectDelete(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var q struct {
		DeleteSessions       bool   `json:"deleteSessions"`
		TargetProjectID      string `json:"targetProjectId"`
		DeleteWorkspaceFiles bool   `json:"deleteWorkspaceFiles"`
	}
	if !readJSON(w, r, &q) {
		return
	}
	result, err := s.Protocol.DeleteProject(r.Context(), protocolCaller(r), r.PathValue("id"), lineage.ProjectDeleteOptions{
		DeleteSessions:       q.DeleteSessions,
		TargetProjectID:      q.TargetProjectID,
		DeleteWorkspaceFiles: q.DeleteWorkspaceFiles,
	})
	if err != nil {
		protocolError(w, err)
		return
	}
	type deletedWorkspace struct {
		WorkspaceID string `json:"workspaceId"`
		DeviceID    string `json:"deviceId"`
		Path        string `json:"path"`
		Removed     bool   `json:"removed"`
		Error       string `json:"error,omitempty"`
	}
	deleted := make([]deletedWorkspace, 0, len(result.Workspaces))
	if q.DeleteWorkspaceFiles {
		for _, ws := range result.Workspaces {
			entry := deletedWorkspace{WorkspaceID: ws.ID, DeviceID: ws.DeviceID, Path: ws.Path}
			if result, err := s.runnerWorkspaceDelete(r.Context(), ws.DeviceID, ws.Path); err != nil {
				entry.Error = err.Error()
			} else {
				entry.Removed = result.Removed
			}
			deleted = append(deleted, entry)
		}
	}
	s.notifyChange("directory")
	s.notifyChange("executions")
	response(w, map[string]any{
		"projectId":  result.ProjectID,
		"sessions":   result.Sessions,
		"workspaces": result.Workspaces,
		"movedTo":    result.MovedTo,
		"deleted":    deleted,
	})
}
