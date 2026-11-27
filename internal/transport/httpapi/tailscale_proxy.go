package httpapi

import (
	"errors"
	"net/http"
)

// TailscaleProxy is the Local-mode capability behind /api/local/tailscale-proxy.
// It only edits a proxy client's own bypass list; subscriptions, generated
// configs and databases are out of scope.
type TailscaleProxy interface {
	Status() (TailscaleProxyStatus, error)
	Apply(client, revision string) (TailscaleProxyResult, error)
	Rollback(client, operationID string) (TailscaleProxyResult, error)
}

// TailscaleProxyClient is one detected client. It deliberately carries no
// configuration content: only names, state and the entries this feature manages.
type TailscaleProxyClient struct {
	Client     string   `json:"client"`
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Running    bool     `json:"running"`
	Mode       string   `json:"mode"`
	Status     string   `json:"status"`
	Reason     string   `json:"reason,omitempty"`
	ManualStep []string `json:"manualSteps,omitempty"`
	Present    []string `json:"present"`
	Pending    []string `json:"pending"`
	// Revision fingerprints the file at detection time; apply must echo it.
	Revision string `json:"revision"`
	// RollbackOperationID is the newest undoable operation for this client.
	RollbackOperationID string `json:"rollbackOperationId,omitempty"`
}

// TailscaleProxySystemProxy is the effective Windows proxy, not a client claim.
type TailscaleProxySystemProxy struct {
	Enabled      bool     `json:"enabled"`
	Server       string   `json:"server"`
	Bypass       []string `json:"bypass"`
	OwningClient string   `json:"owningClient,omitempty"`
	Conflict     string   `json:"conflict,omitempty"`
}

// TailscaleProxyStatus is the GET payload.
type TailscaleProxyStatus struct {
	SystemProxy TailscaleProxySystemProxy `json:"systemProxy"`
	Clients     []TailscaleProxyClient    `json:"clients"`
}

// TailscaleProxyResult is the apply/rollback payload: state, operation id and
// actionable hints only.
type TailscaleProxyResult struct {
	State       string   `json:"state"`
	OperationID string   `json:"operationId,omitempty"`
	Message     string   `json:"message,omitempty"`
	Hints       []string `json:"hints,omitempty"`
}

// ErrStaleProxyRevision means the client's config changed after detection.
var ErrStaleProxyRevision = errors.New("配置在检测后已被修改，请重新检测")

type tailscaleProxyApplyRequest struct {
	Client   string `json:"client"`
	Revision string `json:"revision"`
}

type tailscaleProxyRollbackRequest struct {
	Client      string `json:"client"`
	OperationID string `json:"operationId"`
}

// tailscaleProxyAvailable keeps the routes Local-only: Hub sets Auth, and the
// capability is only wired by the Local composition root.
func (s *Server) tailscaleProxyAvailable() bool {
	return s.Auth == nil && s.TailscaleProxy != nil
}

func supportedProxyClient(client string) bool {
	return client == "flclash" || client == "clash-verge-rev"
}

func (s *Server) tailscaleProxyStatus(w http.ResponseWriter, r *http.Request) {
	if !s.tailscaleProxyAvailable() {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	status, err := s.TailscaleProxy.Status()
	if err != nil {
		fail(w, http.StatusInternalServerError, "无法读取代理客户端状态："+err.Error())
		return
	}
	if status.Clients == nil {
		status.Clients = []TailscaleProxyClient{}
	}
	response(w, status)
}

func (s *Server) tailscaleProxyApply(w http.ResponseWriter, r *http.Request) {
	if !s.tailscaleProxyAvailable() {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	var body tailscaleProxyApplyRequest
	if !readJSON(w, r, &body) {
		return
	}
	if !supportedProxyClient(body.Client) {
		fail(w, http.StatusBadRequest, "不支持的代理客户端")
		return
	}
	result, err := s.TailscaleProxy.Apply(body.Client, body.Revision)
	if err != nil {
		if errors.Is(err, ErrStaleProxyRevision) {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		fail(w, http.StatusInternalServerError, "应用配置失败："+err.Error())
		return
	}
	response(w, result)
}

func (s *Server) tailscaleProxyRollback(w http.ResponseWriter, r *http.Request) {
	if !s.tailscaleProxyAvailable() {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	var body tailscaleProxyRollbackRequest
	if !readJSON(w, r, &body) {
		return
	}
	if !supportedProxyClient(body.Client) {
		fail(w, http.StatusBadRequest, "不支持的代理客户端")
		return
	}
	if body.OperationID == "" {
		fail(w, http.StatusBadRequest, "缺少操作编号")
		return
	}
	result, err := s.TailscaleProxy.Rollback(body.Client, body.OperationID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "撤销失败："+err.Error())
		return
	}
	response(w, result)
}
