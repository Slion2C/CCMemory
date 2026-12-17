package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"agentrepo/internal/devices"
)

const workspaceDeleteTimeout = 30 * time.Second

type pendingWorkspaceDelete struct {
	deviceID string
	waiter   chan devices.WorkspaceDelete
}

type pendingWorkspaceDeleteKey struct {
	server    *Server
	requestID string
}

var pendingWorkspaceDeletes = struct {
	sync.Mutex
	items map[pendingWorkspaceDeleteKey]pendingWorkspaceDelete
}{items: map[pendingWorkspaceDeleteKey]pendingWorkspaceDelete{}}

// runnerWorkspaceDelete asks one online Runner to remove a registered
// workspace directory. The caller has already shown the path to the operator
// and confirmed the deletion.
func (s *Server) runnerWorkspaceDelete(ctx context.Context, deviceID, path string) (devices.WorkspaceDelete, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return devices.WorkspaceDelete{}, errors.New("无法生成删除请求 ID")
	}
	req := devices.WorkspaceDelete{RequestID: "workspace-delete-" + hex.EncodeToString(raw[:]), Path: path}

	s.promptCommandMu.Lock()
	commands := s.promptCommands[deviceID]
	s.promptCommandMu.Unlock()
	if commands == nil {
		return devices.WorkspaceDelete{}, errors.New("目标 Runner 未在线，工作区目录保留")
	}
	waiter := make(chan devices.WorkspaceDelete, 1)
	key := pendingWorkspaceDeleteKey{server: s, requestID: req.RequestID}
	pendingWorkspaceDeletes.Lock()
	pendingWorkspaceDeletes.items[key] = pendingWorkspaceDelete{deviceID: deviceID, waiter: waiter}
	pendingWorkspaceDeletes.Unlock()
	defer func() {
		pendingWorkspaceDeletes.Lock()
		delete(pendingWorkspaceDeletes.items, key)
		pendingWorkspaceDeletes.Unlock()
	}()
	sendCtx, cancel := context.WithTimeout(ctx, workspaceDeleteTimeout)
	defer cancel()
	select {
	case commands <- devices.Presence{Type: "workspace.delete", WorkspaceDelete: &req}:
	case <-sendCtx.Done():
		return devices.WorkspaceDelete{}, errors.New("目标 Runner 繁忙或已离线，工作区目录保留")
	}
	select {
	case result := <-waiter:
		if result.Error != "" {
			return devices.WorkspaceDelete{}, errors.New(result.Error)
		}
		return result, nil
	case <-sendCtx.Done():
		return devices.WorkspaceDelete{}, errors.New("等待 Runner 删除工作区超时，目录可能仍在")
	}
}

func (s *Server) resolveWorkspaceDelete(result devices.WorkspaceDelete, authenticatedDeviceID string) {
	if result.RequestID == "" || authenticatedDeviceID == "" {
		return
	}
	key := pendingWorkspaceDeleteKey{server: s, requestID: result.RequestID}
	pendingWorkspaceDeletes.Lock()
	pending, ok := pendingWorkspaceDeletes.items[key]
	if ok && pending.deviceID == authenticatedDeviceID {
		delete(pendingWorkspaceDeletes.items, key)
	}
	pendingWorkspaceDeletes.Unlock()
	if !ok || pending.deviceID != authenticatedDeviceID {
		return
	}
	select {
	case pending.waiter <- result:
	default:
	}
}
