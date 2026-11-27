package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/access"
	"agentrepo/internal/auth"
	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"github.com/coder/websocket"
)

type remoteFrame struct {
	kind websocket.MessageType
	data []byte
}
type remoteWatcher struct {
	id    string
	conn  *websocket.Conn
	queue chan remoteFrame
	ctx   context.Context
	// remoteOnly marks a controller that asked for remote-control-only use, such
	// as a phone. While it stays attached, the session is not backed up.
	remoteOnly bool
}
type remoteRun struct {
	claim   sessions.RunClaim
	up      *websocket.Conn
	clients map[*remoteWatcher]bool
	ring    []byte
	total   int64
	size    []byte
	// connectOnly marks a session whose output is only relayed while someone
	// watches; its buffer is dropped when the last viewer leaves.
	connectOnly bool
	// demand reports that this Runner gates output on browser subscription, so
	// the Hub must tell it when the first viewer arrives and the last one leaves.
	demand bool
	// upWriteMu serializes Hub-to-Runner writes. Two browsers can attach on
	// different goroutines, and a websocket permits only one concurrent writer.
	// It also guards the in-memory input-lease mirror: a keystroke validates the
	// mirror, takes this lock, re-checks it, and only then writes to the Runner,
	// while every input-lock transition commits SQLite and refreshes the mirror
	// under the same lock.
	upWriteMu sync.Mutex
	// demandDesired is the subscription target of the latest viewer change,
	// demandSent is the target already reported to the Runner, and
	// demandSending is true while one goroutine converges the Runner to
	// demandDesired. All three are guarded by Server.relayMu. A single sender
	// with a target state keeps demand(true)/demand(false) strictly ordered:
	// concurrent viewers cannot race two in-flight frames.
	demandDesired bool
	demandSent    bool
	demandSending bool
	// inputHolder and inputVersion mirror the committed execution input lease so
	// the per-keystroke hot path can reject a stale writer without opening the
	// store's writer transaction. Guarded by upWriteMu.
	inputHolder  string
	inputVersion int64
	// blobKey is the session identity the Runner uses when uploading this Run's
	// content, so the blob routes can find the same pause state.
	blobKey string
}

// blobSessionKey is how the Runner names a session on the blob routes.
func blobSessionKey(run sessions.RunView) string {
	if run.DeviceID == "" || run.NativeKey == "" {
		return ""
	}
	return "device:" + run.DeviceID + ":" + run.NativeKey
}

// RemoteControlPausedSession reports whether the lineage owning this blob session
// currently has a remote-only controller attached. Blob uploads are the content
// path that bypasses the protocol actions, so the pause must be enforced here too.
func (s *Server) RemoteControlPausedSession(sessionKey string) bool {
	if sessionKey == "" {
		return false
	}
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	rr := s.relaySessions[sessionKey]
	if rr == nil {
		return false
	}
	for watcher := range rr.clients {
		if watcher.remoteOnly {
			return true
		}
	}
	return false
}

func (s *Server) acceptRemote(w http.ResponseWriter, r *http.Request) (*websocket.Conn, func(), error) {
	c := http.NewResponseController(w)
	_ = c.SetReadDeadline(time.Time{})
	_ = c.SetWriteDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, s.browserSocketOptions(r))
	if err != nil {
		return nil, nil, err
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closing {
		conn.CloseNow()
		return nil, nil, context.Canceled
	}
	if s.remoteSockets == nil {
		s.remoteSockets = map[*websocket.Conn]bool{}
	}
	s.remoteSockets[conn] = true
	return conn, func() { conn.CloseNow(); s.closeMu.Lock(); delete(s.remoteSockets, conn); s.closeMu.Unlock() }, nil
}
func (s *Server) closeRemoteSockets() {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	for c := range s.remoteSockets {
		c.CloseNow()
	}
}
func remoteWrite(ctx context.Context, c *websocket.Conn, f remoteFrame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wire.WriteTimeout)
	defer cancel()
	return c.Write(ctx, f.kind, f.data)
}
func remoteEnqueue(c *remoteWatcher, f remoteFrame) {
	if c.ctx != nil && c.ctx.Err() != nil {
		return
	}
	select {
	case c.queue <- f:
	default:
		c.conn.CloseNow()
	}
}

// remoteOnlyRequested reads the controller's own declaration that this attachment
// is remote-control-only. A browser cannot set a header on a WebSocket dial, so
// the flag travels as a query parameter or as the persisted per-browser cookie set
// by /api/client-policy. It only ever reduces what the Hub stores for the session,
// so it is a preference rather than a privilege.
func remoteOnlyRequested(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("remoteOnly"))) {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	}
	return remoteOnlyClient(r)
}

// RemoteControlActive reports whether a remote-control-only controller is
// attached to this session. The lineage service consults it on every content
// write: while a phone is controlling the session, backups are paused. The answer
// comes from live attachments, so it clears itself when that client leaves.
func (s *Server) RemoteControlActive(key string) bool {
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	rr := s.relays[key]
	if rr == nil {
		return false
	}
	for watcher := range rr.clients {
		if watcher.remoteOnly {
			return true
		}
	}
	return false
}

// remoteAllowed reports whether a browser principal may observe one execution.
// It keeps the legacy signature for callers that are not on a per-keystroke
// path; the terminal hot path passes its request context so an injected
// exact-key authorizer can answer without listing the directory.
func (s *Server) remoteAllowed(e sessions.ExecutionView, p auth.AuthPrincipal) bool {
	return s.remoteAllowedContext(context.Background(), e, p)
}

// remoteAllowedContext is the per-keystroke and per-heartbeat authorization
// check. A Server with an injected SessionKeyAuthorizer resolves only the runs'
// own session keys; a Server without one keeps the historical full-snapshot
// scan, so restricted-token semantics (including legacy repo aliases) do not
// change until the composition root installs the exact-key authorizer.
func (s *Server) remoteAllowedContext(ctx context.Context, e sessions.ExecutionView, p auth.AuthPrincipal) bool {
	if p.Admin {
		return true
	}
	if p.DeviceID != "" || !p.Authenticated {
		return false
	}
	if s.SessionKeys != nil {
		for _, run := range e.Runs {
			key := blobSessionKey(run)
			if key == "" {
				continue
			}
			item, ok, err := s.SessionKeys.AuthorizeSessionKey(ctx, p.AllowedRepos, key)
			if err != nil || !ok {
				continue
			}
			if item.DeviceID == run.DeviceID && (item.SyncKey == run.NativeKey || item.Key == key) {
				return true
			}
		}
		return false
	}
	all, _, err := s.directory().List()
	if err != nil {
		return false
	}
	for _, item := range access.FilterSessions(all, p.AllowedRepos) {
		for _, run := range e.Runs {
			if item.DeviceID == run.DeviceID && (item.SyncKey == run.NativeKey || item.Key == "device:"+run.DeviceID+":"+run.NativeKey) {
				return true
			}
		}
	}
	return false
}

// terminalDemand reports whether this Runner gates terminal output on browser
// subscription. It is a capability, not a permission: a Hub that does not see it
// keeps the historical behaviour of buffering whatever the Runner sends.
func (s *Server) terminalDemand(ctx context.Context, deviceID string) bool {
	if s.Devices == nil || deviceID == "" {
		return false
	}
	list, err := s.Devices.List(ctx)
	if err != nil {
		return false
	}
	for _, device := range list {
		if device.ID == deviceID {
			return device.Capabilities.TerminalDemand
		}
	}
	return false
}

// setTerminalDemand tells a demand-capable Runner whether a browser is watching.
// It only records the target under relayMu; one sender goroutine per relay
// converges the Runner to it. Frames therefore arrive in the order the target
// states were set, and the final state always wins even when viewers attach and
// leave concurrently.
func (s *Server) setTerminalDemand(rr *remoteRun, active bool) {
	if rr == nil || !rr.demand {
		return
	}
	s.relayMu.Lock()
	rr.demandDesired = active
	start := !rr.demandSending
	if start {
		rr.demandSending = true
	}
	s.relayMu.Unlock()
	if start {
		go s.convergeTerminalDemand(rr)
	}
}

// convergeTerminalDemand sends demand frames until the Runner matches the latest
// desired subscription. demandSending guarantees a single sender, and every
// frame is written under upWriteMu, so a later target can never be reported
// before an earlier one. A failed write leaves demandSending false: the next
// viewer change retries from the then-current target.
func (s *Server) convergeTerminalDemand(rr *remoteRun) {
	for {
		s.relayMu.Lock()
		desired := rr.demandDesired
		if desired == rr.demandSent {
			rr.demandSending = false
			s.relayMu.Unlock()
			return
		}
		up := rr.up
		if s.relays[rr.claim.SessionKey] != rr {
			rr.demandSending = false
			s.relayMu.Unlock()
			return
		}
		s.relayMu.Unlock()

		rr.upWriteMu.Lock()
		writeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := remoteWrite(writeCtx, up, remoteFrame{websocket.MessageText, wire.EncodeDemandFrame(desired)})
		cancel()
		rr.upWriteMu.Unlock()
		if err != nil {
			s.relayMu.Lock()
			rr.demandSending = false
			s.relayMu.Unlock()
			return
		}
		s.relayMu.Lock()
		rr.demandSent = desired
		s.relayMu.Unlock()
	}
}

func (s *Server) remoteRelay(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFrom(r.Context())
	if p.DeviceID == "" || s.Executions == nil {
		fail(w, 403, "需要执行设备凭据")
		return
	}
	e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
	if err != nil {
		executionError(w, err)
		return
	}
	run := e.Runs[e.CurrentRun]
	if run.DeviceID != p.DeviceID || (run.State != "initializing" && run.State != sessions.RunRunning && run.State != sessions.RunStarting) {
		executionError(w, sessions.ErrExecutionFenced)
		return
	}
	conn, closeConn, err := s.acceptRemote(w, r)
	if err != nil {
		return
	}
	defer closeConn()
	conn.SetReadLimit(wire.MaxServerFrame)
	token, _ := bearerToken(r)
	detach, err := s.Devices.Attach(r.Context(), token, func() { conn.CloseNow() })
	if err != nil {
		return
	}
	defer detach()
	ctx, cancel := context.WithCancel(originalStreamContext(r.Context()))
	defer cancel()
	queryCtx := context.WithoutCancel(r.Context())
	firstCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	_, raw, err := conn.Read(firstCtx)
	stop()
	if err != nil {
		return
	}
	var claim sessions.RunClaim
	if json.Unmarshal(raw, &claim) != nil || claim != run.Claim(e.Key) {
		return
	}
	current, err := s.Executions.Get(queryCtx, e.Key)
	if err != nil || current.Fence(claim, false) != nil {
		return
	}
	// Only a connect-only session stops streaming when nobody is watching. A sync
	// session keeps the historical behaviour, so output that arrived before the
	// first viewer is still replayable from the Hub buffer.
	connectOnly := false
	if s.Protocol != nil {
		caller := lineage.Caller{Principal: p.ID, DeviceID: p.DeviceID, Admin: p.Admin, Repos: p.AllowedRepos}
		if state, stateErr := s.Protocol.Get(queryCtx, caller, e.Key); stateErr == nil {
			connectOnly = state.ConnectOnly()
		}
	}
	// Only a Runner that advertises demand gating may receive demand frames: an
	// older Runner would forward an unknown text frame into its terminal input.
	demand := connectOnly && s.terminalDemand(queryCtx, p.DeviceID)
	rr := &remoteRun{
		claim: claim, up: conn, clients: map[*remoteWatcher]bool{},
		size:         wire.EncodeSizeFrame(100, 30),
		demand:       demand,
		connectOnly:  connectOnly,
		inputHolder:  current.InputHolder,
		inputVersion: current.InputVersion,
	}
	if run, ok := e.Runs[e.CurrentRun]; ok {
		rr.blobKey = blobSessionKey(run)
	}
	// Send the handshake reply before publishing the relay. The Runner treats
	// the ready frame as the end of the relay handshake; a browser that attached
	// first must never make the Hub emit a demand frame before it.
	if remoteWrite(ctx, conn, remoteFrame{websocket.MessageText, wire.EncodeRelayReady(demand, false)}) != nil {
		return
	}
	s.relayMu.Lock()
	if s.relays == nil {
		s.relays = map[string]*remoteRun{}
	}
	if s.relaySessions == nil {
		s.relaySessions = map[string]*remoteRun{}
	}
	if old := s.relays[e.Key]; old != nil {
		old.up.CloseNow()
		for c := range old.clients {
			c.conn.CloseNow()
		}
		if old.blobKey != "" && s.relaySessions[old.blobKey] == old {
			delete(s.relaySessions, old.blobKey)
		}
	}
	s.relays[e.Key] = rr
	if rr.blobKey != "" {
		s.relaySessions[rr.blobKey] = rr
	}
	s.relayMu.Unlock()
	defer func() {
		s.relayMu.Lock()
		defer s.relayMu.Unlock()
		if s.relays[e.Key] == rr {
			delete(s.relays, e.Key)
		}
		if rr.blobKey != "" && s.relaySessions[rr.blobKey] == rr {
			delete(s.relaySessions, rr.blobKey)
		}
		for c := range rr.clients {
			c.conn.CloseNow()
		}
	}()
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e, err := s.Executions.Get(queryCtx, claim.SessionKey)
				if err != nil || e.Fence(claim, false) != nil {
					conn.CloseNow()
					return
				}
			}
		}
	}()
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		// Frames are forwarded from the in-memory relay. The 300ms fence ticker
		// above re-checks the claim out of band, so a PTY frame never opens a
		// store read; a stale relay is closed by that ticker at most one period
		// later.
		if kind == websocket.MessageText && wire.ControlType(data) != wire.FrameSize {
			continue
		}
		s.relayMu.Lock()
		if kind == websocket.MessageBinary {
			rr.total += int64(len(data))
			rr.ring = append(rr.ring, data...)
			if len(rr.ring) > wire.RemoteReplayLimit {
				rr.ring = append([]byte(nil), rr.ring[len(rr.ring)-wire.RemoteReplayLimit:]...)
			}
		} else {
			rr.size = append([]byte(nil), data...)
		}
		for c := range rr.clients {
			remoteEnqueue(c, remoteFrame{kind, data})
		}
		s.relayMu.Unlock()
	}
}

func (s *Server) remoteTerminal(w http.ResponseWriter, r *http.Request) {
	if s.Executions == nil {
		fail(w, 404, "接口不存在")
		return
	}
	p, _ := auth.PrincipalFrom(r.Context())
	e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
	if err != nil || !s.remoteAllowedContext(r.Context(), e, p) {
		denyRepo(w)
		return
	}
	s.relayMu.Lock()
	rr := s.relays[e.Key]
	s.relayMu.Unlock()
	if rr == nil {
		fail(w, 409, "远程终端尚未连接，请稍后重试")
		return
	}
	if e.Fence(rr.claim, false) != nil {
		executionError(w, sessions.ErrExecutionFenced)
		return
	}
	guard, err := s.startStreamAuthorization(r, nil)
	if err != nil {
		fail(w, http.StatusUnauthorized, "登录状态已失效")
		return
	}
	defer guard.Stop()
	conn, closeConn, err := s.acceptRemote(w, r)
	if err != nil {
		return
	}
	defer closeConn()
	guard.OnRevoke(func() { conn.CloseNow() })
	conn.SetReadLimit(wire.MaxClientFrame)
	random := make([]byte, 16)
	if _, err = rand.Read(random); err != nil {
		return
	}
	ctx, cancel := context.WithCancel(guard.Context())
	defer cancel()
	queryCtx := context.WithoutCancel(r.Context())
	watcher := &remoteWatcher{id: hex.EncodeToString(random), conn: conn, queue: make(chan remoteFrame, 32), ctx: ctx, remoteOnly: remoteOnlyRequested(r)}
	s.relayMu.Lock()
	if s.relays[e.Key] != rr {
		s.relayMu.Unlock()
		return
	}
	first := len(rr.clients) == 0
	rr.clients[watcher] = true
	remoteEnqueue(watcher, remoteFrame{websocket.MessageText, wire.EncodeModeFrame(false, false)})
	remoteEnqueue(watcher, remoteFrame{websocket.MessageText, rr.size})
	remoteEnqueue(watcher, remoteFrame{websocket.MessageText, wire.EncodeReplayFrame(len(rr.ring), rr.total-int64(len(rr.ring)))})
	if len(rr.ring) > 0 {
		remoteEnqueue(watcher, remoteFrame{websocket.MessageBinary, append([]byte(nil), rr.ring...)})
	}
	s.relayMu.Unlock()
	// The first viewer asks the Runner to start sending; without a viewer the
	// terminal output stays on the machine that owns the process.
	if first {
		s.setTerminalDemand(rr, true)
	}
	defer func() {
		s.relayMu.Lock()
		delete(rr.clients, watcher)
		last := len(rr.clients) == 0
		if last && rr.connectOnly {
			// Connect-only sessions are not backed up while nobody watches, so
			// their buffer is dropped and a later replay reports the gap.
			rr.ring = nil
		}
		// A sync session keeps its bounded replay window: a page refresh
		// detaches and reattaches within a second, and an idle TUI emits no new
		// output in that gap. RemoteReplayLimit keeps it a recent-output buffer.
		s.relayMu.Unlock()
		if last {
			s.setTerminalDemand(rr, false)
		}
		// Release a lease this watcher still owns. Commit and mirror update run
		// under the same mutex a keystroke takes, so no write can slip past the
		// re-check while the lock is changing.
		rr.upWriteMu.Lock()
		current, err := s.Executions.Get(context.Background(), rr.claim.SessionKey)
		if err == nil && current.InputHolder == watcher.id {
			view, applyErr := s.Executions.Apply(context.Background(), current.Key, sessions.ExecutionRequest{Action: "input", Claim: rr.claim, InputVersion: current.InputVersion})
			if applyErr == nil {
				rr.inputHolder, rr.inputVersion = view.InputHolder, view.InputVersion
			}
		}
		rr.upWriteMu.Unlock()
		s.broadcastRemoteMode(rr)
	}()
	var wg sync.WaitGroup
	wg.Add(1)
	defer func() { cancel(); conn.CloseNow(); wg.Wait() }()
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case f := <-watcher.queue:
				if ctx.Err() != nil {
					return
				}
				if remoteWrite(ctx, conn, f) != nil {
					conn.CloseNow()
					return
				}
			case <-ticker.C:
				current, err := s.Executions.Get(queryCtx, rr.claim.SessionKey)
				if err != nil || current.Fence(rr.claim, false) != nil || !s.remoteAllowedContext(queryCtx, current, p) {
					conn.CloseNow()
					return
				}
			}
		}
	}()
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if !guard.Check() || ctx.Err() != nil {
			return
		}
		if kind == websocket.MessageText && wire.ControlType(data) == wire.FrameMode {
			// A mode frame changes (or releases) the lease, so this rare control
			// frame still reads the committed state. PTY data frames below use
			// only the in-memory mirror plus the read-only VerifyControl call.
			current, err := s.Executions.Get(queryCtx, e.Key)
			if err != nil || current.Fence(rr.claim, false) != nil || !s.remoteAllowedContext(queryCtx, current, p) {
				return
			}
			holder := watcher.id
			if !wire.RequestedWritable(data) {
				if current.InputHolder != watcher.id {
					continue
				}
				holder = ""
			}
			if !guard.Check() || ctx.Err() != nil {
				return
			}
			// The lock transition commits SQLite and refreshes the in-memory
			// mirror under the Hub-to-Runner write lock, so a keystroke cannot
			// validate against the lease while it is being handed over.
			if _, err = s.commitRemoteInputLock(queryCtx, rr, sessions.ExecutionRequest{Action: "input", Claim: rr.claim, InputHolder: holder, InputVersion: current.InputVersion}); err != nil {
				return
			}
			s.broadcastRemoteMode(rr)
			continue
		}
		if kind == websocket.MessageText {
			switch wire.ControlType(data) {
			case wire.FrameInput:
				var frame wire.InputFrame
				if json.Unmarshal(data, &frame) != nil {
					continue
				}
				data, err = base64.StdEncoding.DecodeString(frame.Data)
				if err != nil {
					continue
				}
				kind = websocket.MessageBinary
			case wire.FrameSize:
			default:
				continue
			}
		}
		if !guard.Check() || ctx.Err() != nil {
			return
		}
		// Fast path: snapshot the in-memory lease, validate with a read-only
		// store query, then take the Hub-to-Runner write lock and re-check the
		// mirror before forwarding the keyboard bytes. The network write runs
		// outside SQLite: a stalled Runner websocket blocks only this terminal,
		// never the shared writer transaction every other API call needs.
		//
		// Size is a viewport control, not input: it must cross even for a
		// read-only viewer so entering the terminal can fit the shared PTY.
		if kind == websocket.MessageText && wire.ControlType(data) == wire.FrameSize {
			rr.upWriteMu.Lock()
			err = remoteWrite(ctx, rr.up, remoteFrame{kind, data})
			rr.upWriteMu.Unlock()
			if err != nil {
				return
			}
			continue
		}
		rr.upWriteMu.Lock()
		holder, version := rr.inputHolder, rr.inputVersion
		rr.upWriteMu.Unlock()
		if holder != watcher.id {
			continue
		}
		if err := s.Executions.VerifyControl(queryCtx, e.Key, sessions.ExecutionRequest{Claim: rr.claim, InputHolder: watcher.id, InputVersion: version}); err != nil {
			return
		}
		rr.upWriteMu.Lock()
		if rr.inputHolder != watcher.id || rr.inputVersion != version {
			// The lease changed after the read-only check. Drop this stale
			// keystroke instead of writing it for a former holder.
			rr.upWriteMu.Unlock()
			continue
		}
		err = remoteWrite(ctx, rr.up, remoteFrame{kind, data})
		rr.upWriteMu.Unlock()
		if err != nil {
			return
		}
	}
}

// commitRemoteInputLock runs one input-lock transition and refreshes the relay's
// in-memory mirror while still holding upWriteMu. Keystrokes take the same mutex
// between their read-only validation and their network write, so the commit, the
// mirror and the write cannot interleave into a stale-writer window.
func (s *Server) commitRemoteInputLock(ctx context.Context, rr *remoteRun, q sessions.ExecutionRequest) (sessions.ExecutionView, error) {
	rr.upWriteMu.Lock()
	defer rr.upWriteMu.Unlock()
	view, err := s.Executions.Apply(ctx, rr.claim.SessionKey, q)
	if err != nil {
		return view, err
	}
	rr.inputHolder, rr.inputVersion = view.InputHolder, view.InputVersion
	return view, nil
}

func (s *Server) broadcastRemoteMode(rr *remoteRun) {
	e, err := s.Executions.Get(context.Background(), rr.claim.SessionKey)
	if err != nil {
		return
	}
	// Publish the committed lease into the mirror under the write lock. The
	// version comparison keeps a delayed broadcast from rolling the mirror back
	// while a newer transition already advanced it.
	rr.upWriteMu.Lock()
	if e.InputVersion >= rr.inputVersion {
		rr.inputHolder, rr.inputVersion = e.InputHolder, e.InputVersion
	}
	rr.upWriteMu.Unlock()
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	if s.relays[rr.claim.SessionKey] != rr {
		return
	}
	for c := range rr.clients {
		writer := e.InputHolder == c.id
		remoteEnqueue(c, remoteFrame{websocket.MessageText, wire.EncodeModeFrame(e.InputHolder != "", writer)})
	}
}
