package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/devices"
)

const (
	workspaceInitPreviewTimeout = 30 * time.Second
	workspaceInitExecuteTimeout = 3 * time.Minute
)

type pendingWorkspaceInit struct {
	deviceID string
	waiter   chan devices.WorkspaceInit
}

type pendingWorkspaceInitKey struct {
	server    *Server
	requestID string
}

var pendingWorkspaceInits = struct {
	sync.Mutex
	items map[pendingWorkspaceInitKey]pendingWorkspaceInit
}{items: map[pendingWorkspaceInitKey]pendingWorkspaceInit{}}

// hubWorkspaceInit previews or initializes Git in one Runner workspace. The
// wizard always previews first; execute is an explicit operator action.
func (s *Server) hubWorkspaceInit(w http.ResponseWriter, r *http.Request) {
	if s.Devices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	deviceID := r.PathValue("id")
	if deviceID == "" {
		fail(w, http.StatusBadRequest, "缺少设备 ID")
		return
	}
	var body struct {
		Path           string `json:"path"`
		Mode           string `json:"mode"`
		Branch         string `json:"branch"`
		WriteGitignore bool   `json:"writeGitignore"`
		Name           string `json:"name"`
		Email          string `json:"email"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	mode := strings.TrimSpace(body.Mode)
	if mode == "" {
		mode = "preview"
	}
	if mode != "preview" && mode != "execute" {
		fail(w, http.StatusBadRequest, "无效的初始化模式")
		return
	}
	result, err := s.runnerWorkspaceInit(r.Context(), deviceID, devices.WorkspaceInit{
		Path:           body.Path,
		Mode:           mode,
		Branch:         body.Branch,
		WriteGitignore: body.WriteGitignore,
		Name:           body.Name,
		Email:          body.Email,
	})
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	response(w, result)
}

func (s *Server) runnerWorkspaceInit(ctx context.Context, deviceID string, req devices.WorkspaceInit) (devices.WorkspaceInit, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return devices.WorkspaceInit{}, errors.New("无法生成初始化请求 ID")
	}
	req.RequestID = "git-init-" + hex.EncodeToString(raw[:])

	s.promptCommandMu.Lock()
	commands := s.promptCommands[deviceID]
	s.promptCommandMu.Unlock()
	if commands == nil {
		return devices.WorkspaceInit{}, errors.New("目标 Runner 未在线，无法初始化 Git")
	}
	timeout := workspaceInitPreviewTimeout
	if req.Mode == "execute" {
		timeout = workspaceInitExecuteTimeout
	}
	waiter := make(chan devices.WorkspaceInit, 1)
	key := pendingWorkspaceInitKey{server: s, requestID: req.RequestID}
	pendingWorkspaceInits.Lock()
	pendingWorkspaceInits.items[key] = pendingWorkspaceInit{deviceID: deviceID, waiter: waiter}
	pendingWorkspaceInits.Unlock()
	defer func() {
		pendingWorkspaceInits.Lock()
		delete(pendingWorkspaceInits.items, key)
		pendingWorkspaceInits.Unlock()
	}()
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case commands <- devices.Presence{Type: "workspace.init", WorkspaceInit: &req}:
	case <-sendCtx.Done():
		return devices.WorkspaceInit{}, errors.New("目标 Runner 繁忙或已离线，无法初始化 Git")
	}
	select {
	case result := <-waiter:
		if result.Error != "" {
			return devices.WorkspaceInit{}, errors.New(result.Error)
		}
		return result, nil
	case <-sendCtx.Done():
		return devices.WorkspaceInit{}, errors.New("等待 Runner 初始化 Git 超时")
	}
}

func (s *Server) resolveWorkspaceInit(result devices.WorkspaceInit, authenticatedDeviceID string) {
	if result.RequestID == "" || authenticatedDeviceID == "" {
		return
	}
	key := pendingWorkspaceInitKey{server: s, requestID: result.RequestID}
	pendingWorkspaceInits.Lock()
	pending, ok := pendingWorkspaceInits.items[key]
	if ok && pending.deviceID == authenticatedDeviceID {
		delete(pendingWorkspaceInits.items, key)
	}
	pendingWorkspaceInits.Unlock()
	if !ok || pending.deviceID != authenticatedDeviceID {
		return
	}
	select {
	case pending.waiter <- result:
	default:
	}
}
