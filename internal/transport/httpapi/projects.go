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
