package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"time"

	"agentrepo/internal/devices"
)

const browseDirectoryTimeout = 10 * time.Second

type pendingBrowse struct {
	deviceID string
	waiter   chan devices.BrowseDirectory
}

type pendingBrowseKey struct {
	server    *Server
	requestID string
}

var pendingBrowses = struct {
	sync.Mutex
	items map[pendingBrowseKey]pendingBrowse
}{items: map[pendingBrowseKey]pendingBrowse{}}

func (s *Server) hubDeviceBrowse(w http.ResponseWriter, r *http.Request) {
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
		Path string `json:"path"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	result, err := s.browseRunnerDirectory(r.Context(), deviceID, body.Path)
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	response(w, result)
}

func (s *Server) browseRunnerDirectory(ctx context.Context, deviceID, path string) (devices.BrowseDirectory, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return devices.BrowseDirectory{}, errors.New("无法生成目录浏览请求 ID")
	}
	requestID := "browse-" + hex.EncodeToString(raw[:])

	s.promptCommandMu.Lock()
	commands := s.promptCommands[deviceID]
	s.promptCommandMu.Unlock()
	if commands == nil {
		return devices.BrowseDirectory{}, errors.New("目标 Runner 未在线，无法浏览目录")
	}

	waiter := make(chan devices.BrowseDirectory, 1)
	key := pendingBrowseKey{server: s, requestID: requestID}
	pendingBrowses.Lock()
	pendingBrowses.items[key] = pendingBrowse{deviceID: deviceID, waiter: waiter}
	pendingBrowses.Unlock()
	defer func() {
		pendingBrowses.Lock()
		delete(pendingBrowses.items, key)
		pendingBrowses.Unlock()
	}()

	req := devices.BrowseDirectory{
		RequestID: requestID,
		Path:      path,
	}
	sendCtx, cancel := context.WithTimeout(ctx, browseDirectoryTimeout)
	defer cancel()

	select {
	case commands <- devices.Presence{Type: "directory.list", BrowseDirectory: &req}:
	case <-sendCtx.Done():
		return devices.BrowseDirectory{}, errors.New("目标 Runner 繁忙或已离线，无法浏览目录")
	}

	select {
	case result := <-waiter:
		if result.Error != "" {
			return devices.BrowseDirectory{}, errors.New(result.Error)
		}
		return result, nil
	case <-sendCtx.Done():
		return devices.BrowseDirectory{}, errors.New("等待 Runner 返回目录列表超时")
	}
}

func (s *Server) resolveBrowseDirectory(result devices.BrowseDirectory, authenticatedDeviceID string) {
	if result.RequestID == "" || authenticatedDeviceID == "" {
		return
	}
	key := pendingBrowseKey{server: s, requestID: result.RequestID}
	pendingBrowses.Lock()
	pending, ok := pendingBrowses.items[key]
	if ok && pending.deviceID == authenticatedDeviceID {
		delete(pendingBrowses.items, key)
	}
	pendingBrowses.Unlock()
	if !ok || pending.deviceID != authenticatedDeviceID {
		return
	}
	select {
	case pending.waiter <- result:
	default:
	}
}
