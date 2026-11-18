package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"agentrepo/internal/hubctl"
)

// HubLauncher is the local-mode capability that starts a Hub child process.
type HubLauncher interface {
	Start(context.Context, hubctl.Spec) (hubctl.Status, error)
	Stop(context.Context) (hubctl.Status, error)
	Status() hubctl.Status
	Refresh(context.Context)
	Defaults() (int, string)
}

func (s *Server) hubLauncherAvailable() bool {
	// Hub mode sets Auth; the launcher belongs to the unauthenticated Local UI.
	return s.Auth == nil && s.HubLauncher != nil
}

type hubLaunchRequest struct {
	Port     int    `json:"port"`
	DataDir  string `json:"dataDir"`
	Password string `json:"password"`
}

func hubLauncherPayload(launcher HubLauncher) map[string]any {
	status := launcher.Status()
	port, dataDir := launcher.Defaults()
	payload := map[string]any{
		"state":          status.State,
		"port":           status.Port,
		"url":            status.URL,
		"dataDir":        status.DataDir,
		"error":          status.Error,
		"external":       status.External,
		"defaultPort":    port,
		"defaultDataDir": dataDir,
	}
	if !status.StartedAt.IsZero() {
		payload["startedAt"] = status.StartedAt.Format(time.RFC3339)
	}
	return payload
}

func (s *Server) hubLauncherStatus(w http.ResponseWriter, r *http.Request) {
	if !s.hubLauncherAvailable() {
		fail(w, http.StatusNotFound, "当前模式不支持启动 Hub")
		return
	}
	s.HubLauncher.Refresh(r.Context())
	response(w, hubLauncherPayload(s.HubLauncher))
}

func (s *Server) hubLauncherStart(w http.ResponseWriter, r *http.Request) {
	if !s.hubLauncherAvailable() {
		fail(w, http.StatusNotFound, "当前模式不支持启动 Hub")
		return
	}
	var body hubLaunchRequest
	if !readJSON(w, r, &body) {
		return
	}
	status, err := s.HubLauncher.Start(r.Context(), hubctl.Spec{
		Port:     body.Port,
		DataDir:  body.DataDir,
		Password: body.Password,
	})
	if err != nil {
		statusCode := http.StatusInternalServerError
		switch {
		case errors.Is(err, hubctl.ErrInvalid):
			statusCode = http.StatusBadRequest
		case errors.Is(err, hubctl.ErrBusy), errors.Is(err, hubctl.ErrPortInUse):
			statusCode = http.StatusConflict
		}
		payload := map[string]any{"error": err.Error(), "state": status.State}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(statusCode)
		_ = json.NewEncoder(w).Encode(payload)
		return
	}
	response(w, hubLauncherPayload(s.HubLauncher))
}

func (s *Server) hubLauncherStop(w http.ResponseWriter, r *http.Request) {
	if !s.hubLauncherAvailable() {
		fail(w, http.StatusNotFound, "当前模式不支持启动 Hub")
		return
	}
	if _, err := s.HubLauncher.Stop(r.Context()); err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	response(w, hubLauncherPayload(s.HubLauncher))
}
