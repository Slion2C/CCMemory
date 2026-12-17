package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	devices "agentrepo/internal/devices"
	hubwire "agentrepo/internal/protocol/hub"
	"agentrepo/internal/sessions"

	"github.com/coder/websocket"
)

func (s *Server) createPairing(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if s.Devices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	var body struct {
		DeviceName      string   `json:"deviceName"`
		AllowedRepos    []string `json:"allowedRepos"`
		ConfirmAllRepos bool     `json:"confirmAllRepos"`
	}
	if !readAuthJSON(w, r, &body) {
		return
	}
	repos, err := s.validateNewGrant(body.AllowedRepos, body.ConfirmAllRepos)
	if err != nil {
		writeGrantError(w, err)
		return
	}
	pairing, err := s.Devices.CreatePairing(r.Context(), body.DeviceName, repos)
	if err != nil {
		writeHubError(w, err)
		return
	}
	response(w, pairing)
}

func (s *Server) pairDevice(w http.ResponseWriter, r *http.Request) {
	if s.Devices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	// Pairing redemption is unauthenticated, so it shares the login IP limiter:
	// one flood of bad one-time codes must not reach SQLite or the global
	// Devices.mu at full rate. The per-IP bucket is distinct from login's, so
	// pairing misses cannot lock an administrator out of the password form.
	limiter, limitErr := s.loginLimit()
	if limitErr != nil {
		fail(w, http.StatusInternalServerError, "配对暂不可用")
		return
	}
	finish, retry := limiter.reserve("pair:"+s.loginIdentity(r), func() string { return "token" })
	if finish == nil {
		seconds := int((retry + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		fail(w, http.StatusTooManyRequests, "配对尝试过多，请稍后重试")
		return
	}
	success, countFailure := false, true
	defer func() { finish(success, countFailure) }()
	var body hubwire.PairRequest
	if !readAuthJSON(w, r, &body) {
		return
	}
	token, err := s.Devices.Pair(r.Context(), devices.PairInput(body))
	if err != nil {
		// Server-side failures must not burn the IP's credential quota, mirroring
		// the login handler.
		if hubErrorIsServerFailure(err) {
			countFailure = false
		}
		writeHubError(w, err)
		return
	}
	success = true
	s.notifyChange("devices")
	response(w, map[string]string{"deviceToken": token, "deviceId": body.DeviceID})
}

// hubErrorIsServerFailure mirrors writeHubError's 500 mapping for the rate
// limiter: only credential rejections count as a failed pairing attempt.
func hubErrorIsServerFailure(err error) bool {
	switch {
	case errors.Is(err, devices.ErrPairingRejected), errors.Is(err, devices.ErrDeviceToken),
		errors.Is(err, devices.ErrDeviceNotFound), errors.Is(err, devices.ErrLocalDevice):
		return false
	default:
		return strings.Contains(err.Error(), "无法")
	}
}

func (s *Server) listDevices(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if s.Devices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	devices, err := s.Devices.List(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "无法读取设备列表")
		return
	}
	response(w, map[string]any{"devices": devices})
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if s.Devices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	if err := s.Devices.Revoke(r.Context(), r.PathValue("id")); err != nil {
		writeHubError(w, err)
		return
	}
	s.notifyChange("devices")
	s.notifyChange("directory")
	response(w, map[string]string{"status": "revoked"})
}

func (s *Server) runnerSocket(w http.ResponseWriter, r *http.Request) {
	// Register before any database read. A handler that loses the race with
	// shutdown must not call Authenticate after SQLite has been closed.
	if !s.trackRunner() {
		fail(w, http.StatusServiceUnavailable, "服务正在关闭")
		return
	}
	defer func() {
		if s.afterRunner != nil {
			s.afterRunner()
		}
		s.runners.Done()
	}()
	if s.Devices == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	token, ok := bearerToken(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "设备令牌无效")
		return
	}
	device, err := s.Devices.Authenticate(r.Context(), token)
	if err != nil {
		fail(w, http.StatusUnauthorized, "设备令牌无效")
		return
	}
	// Hijacked sockets must not inherit the HTTP server's read and write
	// deadlines, or the control channel dies after ReadTimeout.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	// Authenticate above can succeed, then Revoke can run, before the socket
	// is published. Attach checks the token again under the same lock as Revoke.
	generation, unregister, err := s.Devices.AttachWithGeneration(r.Context(), token, func() {
		// Close waits for a peer close frame and can block for about five
		// seconds. Revoke must drop the TCP connection without that handshake.
		_ = conn.CloseNow()
	})
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	defer func() { unregister(); s.notifyChange("devices"); s.notifyChange("executions") }()
	s.executionMu.Lock()
	s.nextExecutionConnection++
	executionConnection := s.nextExecutionConnection
	s.executionMu.Unlock()
	helloReceived := false
	if s.Executions != nil {
		defer func() {
			if !helloReceived {
				return
			}
			_ = s.Devices.WithGeneration(device.ID, generation, func() error {
				s.executionMu.Lock()
				defer s.executionMu.Unlock()
				if s.executionConnections[device.ID] != executionConnection {
					return nil
				}
				return s.Executions.Recover(context.Background(), device.ID, "")
			})
		}()
	}
	conn.SetReadLimit(4 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	refresh, detachRefresh := s.Devices.SubscribeRefresh()
	defer detachRefresh()
	var scans <-chan struct{}
	if scanner, ok := s.Devices.(interface {
		SubscribeScan(string) (chan struct{}, func())
	}); ok {
		ch, detach := scanner.SubscribeScan(device.ID)
		scans = ch
		defer detach()
	}
	refreshDone := make(chan struct{})
	commandReady := make(chan struct{})
	commandsStarted := false
	promptCommands := make(chan devices.Presence, 8)
	s.registerPromptCommands(device.ID, promptCommands)
	defer s.unregisterPromptCommands(device.ID, promptCommands)
	go func() {
		defer close(refreshDone)
		select {
		case <-ctx.Done():
			return
		case <-commandReady:
		}
		for {
			kind := "refresh"
			var payload []byte
			select {
			case <-ctx.Done():
				return
			case <-refresh:
			case <-scans:
				kind = "scan"
			case frame := <-promptCommands:
				payload, _ = json.Marshal(frame)
			}
			writeCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			if payload == nil {
				payload, _ = json.Marshal(map[string]string{"type": kind})
			}
			err := conn.Write(writeCtx, websocket.MessageText, payload)
			stop()
			if err != nil {
				_ = conn.CloseNow()
				return
			}
		}
	}()
	defer func() { cancel(); <-refreshDone }()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var frame hubwire.RunnerFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			return
		}
		switch frame.Type {
		case "attachment.result":
			if frame.PromptAttachment != nil {
				// Bind the callback to the authenticated device: another Runner
				// must not resolve (and thereby hijack) this request by forging
				// its RequestID.
				s.resolvePromptAttachment(*frame.PromptAttachment, device.ID)
			}
			continue
		case "directory.result":
			if frame.BrowseDirectory != nil {
				s.resolveBrowseDirectory(*frame.BrowseDirectory, device.ID)
			}
			continue
		case "workspace.init.result":
			if frame.WorkspaceInit != nil {
				s.resolveWorkspaceInit(*frame.WorkspaceInit, device.ID)
			}
			continue
		case "workspace.delete.result":
			if frame.WorkspaceDelete != nil {
				s.resolveWorkspaceDelete(*frame.WorkspaceDelete, device.ID)
			}
			continue
		case "hello", "heartbeat", "capabilities":
			if s.Executions != nil && frame.Type == "hello" {
				if err := s.Devices.WithGeneration(device.ID, generation, func() error {
					s.executionMu.Lock()
					defer s.executionMu.Unlock()
					if s.executionConnections == nil {
						s.executionConnections = map[string]uint64{}
					}
					if s.executionConnections[device.ID] > executionConnection {
						return sessions.ErrExecutionFenced
					}
					s.executionConnections[device.ID] = executionConnection
					helloReceived = true
					return s.Executions.Recover(ctx, device.ID, frame.RuntimeID)
				}); err != nil {
					return
				}
			}
		case "workspaces":
			if err := s.Devices.ApplyWorkspacesForGeneration(ctx, device.ID, generation, devices.Presence(frame)); err != nil {
				return
			}
		case "history_batch":
			if err := devices.ValidateHistoryBatch(devices.Presence(frame)); err != nil {
				writeRunnerError(ctx, conn, frame.SessionKey, err)
				return
			}
			boundary, seq, err := s.Devices.ApplyHistoryBatchForGeneration(ctx, device.ID, generation, devices.Presence(frame))
			if err != nil {
				if errors.Is(err, sessions.ErrExecutionFenced) {
					raw, _ := json.Marshal(hubwire.RunnerFrame{Type: "fenced", SessionKey: frame.SessionKey, RunClaim: frame.RunClaim, Error: err.Error()})
					_ = conn.Write(ctx, websocket.MessageText, raw)
				} else {
					writeRunnerError(ctx, conn, frame.SessionKey, err)
				}
				// A catalog upload can race first ownership registration. Reject
				// the batch, but let the same runtime fetch its new claim. Closing
				// its control socket here would turn a valid start into unknown.
				if errors.Is(err, sessions.ErrExecutionFenced) {
					continue
				}
				return
			}
			publisher := s.Events
			if publisher == nil {
				if fallback, ok := s.Sessions.(EventService); ok {
					publisher = fallback
				}
			}
			if publisher != nil && seq > 0 {
				publisher.PublishEvent(sessions.HubEvent{Seq: seq, EventType: "history_appended", DeviceID: device.ID, SessionKey: frame.SessionKey, RepoKey: publisher.EventRepoKey(device.ID, frame.SessionKey), CommittedOffset: boundary.CommittedOffset, SyncedRecords: boundary.SyncedRecords, CreatedAt: boundary.SyncedAt})
			}
			alive, err := s.Devices.Touch(ctx, device.ID, devices.Presence(frame))
			if err != nil || !alive {
				return
			}
			ack, err := json.Marshal(map[string]any{"type": "history_ack", "sessionKey": frame.SessionKey, "committedOffset": boundary.CommittedOffset, "syncedRecords": boundary.SyncedRecords, "eventSeq": seq})
			if err != nil {
				return
			}
			if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
				return
			}
			continue
		default:
			continue
		}
		alive, err := s.Devices.Touch(ctx, device.ID, devices.Presence(frame))
		if err != nil || !alive {
			return
		}
		switch frame.Type {
		case "hello", "capabilities":
			s.notifyChange("devices")
		case "workspaces":
			s.notifyChange("directory")
		}
		ackPayload := map[string]any{"type": frame.Type}
		if frame.Type == "hello" {
			ackPayload["scanRequested"] = true
			if cursors, err := s.Devices.SyncCursors(ctx, device.ID); err == nil {
				ackPayload["type"] = "hello_ack"
				ackPayload["historyCursors"] = cursors
			}
		}
		ack, err := json.Marshal(ackPayload)
		if err != nil {
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
			return
		}
		if frame.Type == "hello" && !commandsStarted {
			close(commandReady)
			commandsStarted = true
		}
	}
}

func writeRunnerError(ctx context.Context, conn *websocket.Conn, sessionKey string, err error) {
	if err == nil {
		return
	}
	payload, marshalErr := json.Marshal(map[string]any{"type": "error", "sessionKey": sessionKey, "error": err.Error()})
	if errors.Is(err, sessions.ErrExecutionFenced) {
		payload, marshalErr = json.Marshal(map[string]any{"type": "fenced", "sessionKey": sessionKey, "error": err.Error()})
	}
	if marshalErr != nil {
		return
	}
	_ = conn.Write(ctx, websocket.MessageText, payload)
}

func writeHubError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devices.ErrPairingRejected), errors.Is(err, devices.ErrDeviceToken):
		fail(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, devices.ErrDeviceNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, devices.ErrLocalDevice):
		fail(w, http.StatusConflict, err.Error())
	default:
		if strings.Contains(err.Error(), "无法") {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		fail(w, http.StatusBadRequest, err.Error())
	}
}
