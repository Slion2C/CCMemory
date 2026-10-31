package terminal

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aymanbagabas/go-pty"
	"github.com/coder/websocket"
)

// ReplayLimit is the rolling output buffer every browser terminal can replay.
// It is a raw byte window, not a screen snapshot.
const ReplayLimit = 1 << 20

// ReplayNotice is the replay caveat the UI and docs must state verbatim: the
// browser receives the most recent raw output, not the whole screen.
const ReplayNotice = "重连后补显最近 1 MiB 输出；这只是最近输出的重放，不是完整屏幕快照。"

const (
	// clientQueue bounds each browser's pending output. A full queue disconnects
	// that browser instead of blocking the Agent or the native console.
	clientQueue = 32
	// writeTimeout bounds one WebSocket write; a client that cannot take a frame
	// in this window is treated as slow.
	writeTimeout = 5 * time.Second
	// inputChunkBytes is the documented browser-side chunk size (16 KiB). The
	// web client never sends a larger keyboard/paste frame; keep in sync with
	// web/src/input.ts.
	inputChunkBytes = 16 << 10
	// maxClientFrame bounds browser-to-service frames: four documented chunks.
	// A large paste is split by the client instead of tripping this limit.
	maxClientFrame = 4 * inputChunkBytes
	// maxServerFrame leaves room for a full 1 MiB replay plus control frames.
	maxServerFrame = 2 << 20

	// Browser-requested PTY sizes are clamped to these bounds. Clamping (rather
	// than silently dropping an out-of-range request) keeps the browser's fit
	// and the shared PTY consistent.
	MinCols = 20
	MaxCols = 400
	MinRows = 5
	MaxRows = 200
)

// endpoint is the worker's loopback terminal-channel record stored at
// <data-dir>/launches/<id>.endpoint. The service reads it; a browser never does,
// so the random token and worker port stay local to the backend.
type endpoint struct {
	Address string `json:"address"`
	Token   string `json:"token"`
}

func endpointPathFor(specPath string) string {
	return strings.TrimSuffix(specPath, filepath.Ext(specPath)) + ".endpoint"
}

// frame is one queued browser delivery. Only binary output flows through the
// queue; handshake and control frames are written directly.
type frame struct {
	kind websocket.MessageType
	data []byte
}

// bridgeClient is one browser watching the shared PTY.
type bridgeClient struct {
	conn    *websocket.Conn
	send    chan frame
	done    chan struct{}
	once    sync.Once
	writeMu sync.Mutex
	cancel  context.CancelFunc
	// seq orders clients by connection time so the input lease can pass to a
	// deterministic browser when its holder disconnects.
	seq int64
}

func (c *bridgeClient) write(ctx context.Context, f frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	timeout, done := context.WithTimeout(ctx, writeTimeout)
	defer done()
	return c.conn.Write(timeout, f.kind, f.data)
}

// Bridge fans the single PTY output stream out to browsers, keeps the rolling
// replay window, and gates input. It is the worker side of the terminal
// protocol; the service proxies to it over loopback.
//
// Writability is launch-wide and owned here: the explicit mode frame flips
// b.writable, and the bridge is the single authority the service and every
// browser follow. When input is enabled exactly one attached browser holds the
// input lease (b.writer) so two writable windows can never interleave bytes
// silently; everyone else is told who is typing.
type Bridge struct {
	mu       sync.Mutex
	inputMu  sync.Mutex
	pty      pty.Pty
	ring     []byte
	total    int64
	clients  map[*bridgeClient]struct{}
	cols     int
	rows     int
	writable bool
	writer   *bridgeClient
	nextSeq  int64
	closed   bool
	// queue is the per-client frame budget; tests may lower it.
	queue int
}

func newBridge(p pty.Pty, cols, rows int, writable bool) *Bridge {
	return &Bridge{
		pty:      p,
		clients:  map[*bridgeClient]struct{}{},
		cols:     cols,
		rows:     rows,
		writable: writable,
		queue:    clientQueue,
	}
}

// Writable reports the current launch-wide protocol mode.
func (b *Bridge) Writable() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.writable
}

// SetWritable flips the explicit, worker-owned input switch without a requesting
// browser. The worker normally goes through the mode control frame (which also
// assigns the writer lease); this seam exists for tests and future embedding.
func (b *Bridge) SetWritable(writable bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setWritableLocked(writable, nil)
}

// setWritableLocked applies a mode change and broadcasts the resulting
// per-browser view. Disabling always drops the lease so input stops
// immediately; enabling grants it to the requester when it is still free.
func (b *Bridge) setWritableLocked(writable bool, requester *bridgeClient) {
	b.writable = writable
	switch {
	case !writable:
		b.writer = nil
	case b.writer != nil:
		// Keep the current single writer.
	case requester != nil && b.hasClientLocked(requester):
		b.writer = requester
	default:
		b.writer = b.oldestLocked()
	}
	b.broadcastModeLocked()
}

func (b *Bridge) hasClientLocked(client *bridgeClient) bool {
	_, ok := b.clients[client]
	return ok
}

// oldestLocked picks the longest-connected browser as the next writer.
func (b *Bridge) oldestLocked() *bridgeClient {
	var oldest *bridgeClient
	for client := range b.clients {
		if oldest == nil || client.seq < oldest.seq {
			oldest = client
		}
	}
	return oldest
}

// broadcastModeLocked sends every attached browser its own writability view:
// the launch-wide mode plus whether this particular client may type.
func (b *Bridge) broadcastModeLocked() {
	for client := range b.clients {
		writer := b.writable && b.writer == client
		b.enqueueControlLocked(client, modeFrame(b.writable, writer, modeReason(b.writable, writer)))
	}
}

// broadcastSizeLocked reports the applied PTY size to every browser.
func (b *Bridge) broadcastSizeLocked() {
	size := mustJSON(map[string]any{"type": "size", "cols": b.cols, "rows": b.rows})
	for client := range b.clients {
		b.enqueueControlLocked(client, size)
	}
}

// enqueueControlLocked never blocks on a browser. A browser that cannot take a
// control frame is already being dropped by the output backpressure path; the
// worker stays authoritative and the next mode change re-syncs it.
func (b *Bridge) enqueueControlLocked(client *bridgeClient, data []byte) {
	select {
	case client.send <- frame{kind: websocket.MessageText, data: data}:
	default:
	}
}

// WriteInput writes to the shared PTY under the same lock the native console
// input uses, so native and browser input cannot interleave mid-frame.
func (b *Bridge) WriteInput(p []byte) (int, error) {
	b.inputMu.Lock()
	defer b.inputMu.Unlock()
	return b.pty.Write(p)
}

// resize clamps, applies and broadcasts an explicit browser size. It is the
// only path that changes the shared PTY size from the web side; the native
// console does not resize it automatically either.
func (b *Bridge) resize(cols, rows int) {
	cols, rows = clampSize(cols, rows)
	b.mu.Lock()
	if b.closed || (b.cols == cols && b.rows == rows) {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()

	// Serialize with PTY writes so the new size is in effect before the next
	// input frame reaches the console.
	b.inputMu.Lock()
	err := b.pty.Resize(cols, rows)
	b.inputMu.Unlock()
	if err != nil {
		return
	}

	b.mu.Lock()
	if !b.closed {
		b.cols, b.rows = cols, rows
		b.broadcastSizeLocked()
	}
	b.mu.Unlock()
}

func clampSize(cols, rows int) (int, int) {
	return min(max(cols, MinCols), MaxCols), min(max(rows, MinRows), MaxRows)
}

// Write records output in the rolling replay window and fans it out. It never
// blocks on a browser: a full queue disconnects that browser. The Agent and the
// native console are unaffected.
func (b *Bridge) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.total += int64(len(p))
	b.ring = append(b.ring, p...)
	if len(b.ring) > 2*ReplayLimit {
		b.ring = append(b.ring[:0], b.ring[len(b.ring)-ReplayLimit:]...)
	}
	if b.closed || len(b.clients) == 0 {
		return len(p), nil
	}
	// One immutable copy is shared by every queued client; Conn.Write treats it
	// as read-only.
	data := append([]byte{}, p...)
	out := frame{kind: websocket.MessageBinary, data: data}
	for client := range b.clients {
		select {
		case client.send <- out:
		default:
			// Bounded per-browser queue: this client is too slow. Drop it
			// rather than letting it block the PTY reader.
			b.dropLocked(client)
		}
	}
	return len(p), nil
}

// Close ends every browser attachment; the PTY/Agent lifecycle stays with the
// worker.
func (b *Bridge) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for client := range b.clients {
		b.dropLocked(client)
	}
}

func (b *Bridge) dropLocked(client *bridgeClient) {
	if _, ok := b.clients[client]; !ok {
		return
	}
	delete(b.clients, client)
	client.once.Do(func() {
		close(client.done)
		client.cancel()
	})
	if b.writer == client {
		// The remaining browser gets the lease so web input keeps working, and
		// everyone is told who may type now.
		b.writer = nil
		if b.writable {
			b.writer = b.oldestLocked()
		}
		b.broadcastModeLocked()
	}
}

func (b *Bridge) remove(client *bridgeClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropLocked(client)
}

// recentLocked returns a copy of the most recent ReplayLimit bytes.
func (b *Bridge) recentLocked() []byte {
	start := len(b.ring) - ReplayLimit
	if start < 0 {
		start = 0
	}
	return append([]byte{}, b.ring[start:]...)
}

// ServeHTTP attaches one browser to the shared PTY. The handshake always starts
// with mode, size and replay-marker controls, then the raw replay bytes, then
// live output.
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// WebSocket connections outlive the server's HTTP timeouts.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxClientFrame)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &bridgeClient{
		conn:   conn,
		send:   make(chan frame, b.queue),
		done:   make(chan struct{}),
		cancel: cancel,
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = conn.Close(websocket.StatusGoingAway, "原生终端已退出，请重新打开会话")
		return
	}
	b.nextSeq++
	client.seq = b.nextSeq
	b.clients[client] = struct{}{}
	// With input already enabled and no other window holding the lease, the
	// newly attached browser becomes the writer; otherwise it is an observer
	// and is told who is typing.
	if b.writable && b.writer == nil {
		b.writer = client
	}
	replay := b.recentLocked()
	dropped := b.total - int64(len(replay))
	writable, writer, cols, rows := b.writable, b.writable && b.writer == client, b.cols, b.rows
	b.mu.Unlock()

	initial := []frame{
		{kind: websocket.MessageText, data: modeFrame(writable, writer, modeReason(writable, writer))},
		{kind: websocket.MessageText, data: mustJSON(map[string]any{
			"type": "size", "cols": cols, "rows": rows,
		})},
		{kind: websocket.MessageText, data: mustJSON(map[string]any{
			"type": "replay", "limit": ReplayLimit, "bytes": len(replay),
			"dropped": dropped, "notice": ReplayNotice,
		})},
	}
	if len(replay) > 0 {
		initial = append(initial, frame{kind: websocket.MessageBinary, data: replay})
	}
	for _, f := range initial {
		if err := client.write(ctx, f); err != nil {
			b.remove(client)
			return
		}
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case f := <-client.send:
				if err := client.write(ctx, f); err != nil {
					cancel()
					return
				}
			case <-client.done:
				// Slow client: the queue or a write timed out. Close without a
				// handshake so a non-reading peer cannot block us.
				_ = conn.CloseNow()
				cancel()
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if kind == websocket.MessageBinary {
			b.input(client, data)
			continue
		}
		b.control(client, data)
	}

	b.remove(client)
	cancel()
	<-writerDone
}

// input applies the worker-level gate to raw PTY input frames: the launch must
// be writable and this browser must hold the single-writer lease.
func (b *Bridge) input(client *bridgeClient, data []byte) {
	b.mu.Lock()
	allowed := !b.closed && b.writable && b.writer == client
	b.mu.Unlock()
	if !allowed {
		return
	}
	_, _ = b.WriteInput(data)
}

// control handles the designed JSON control frames. The worker is the single
// authority for writability and the applied size; browsers only request
// changes and then follow the broadcast state.
func (b *Bridge) control(client *bridgeClient, data []byte) {
	var message struct {
		Type     string `json:"type"`
		Writable bool   `json:"writable"`
		Data     string `json:"data"`
		Cols     int    `json:"cols"`
		Rows     int    `json:"rows"`
	}
	if json.Unmarshal(data, &message) != nil {
		return
	}
	switch message.Type {
	case "mode":
		b.mu.Lock()
		b.setWritableLocked(message.Writable, client)
		b.mu.Unlock()
	case "input":
		raw, err := base64.StdEncoding.DecodeString(message.Data)
		if err != nil {
			return
		}
		b.input(client, raw)
	case "size":
		b.resize(message.Cols, message.Rows)
	}
}

// modeReason explains, for one browser, why it can or cannot type right now.
func modeReason(writable, writer bool) string {
	switch {
	case writable && writer:
		return ""
	case writable:
		return "另一个窗口正在输入；关闭该窗口或将其切回只读后，本窗口才能输入"
	default:
		return "网页终端当前为只读模式；开启“网页输入”后才能输入"
	}
}

func modeFrame(writable, writer bool, reason string) []byte {
	message := map[string]any{"type": "mode", "writable": writable, "writer": writer}
	if reason != "" {
		message["reason"] = reason
	}
	return mustJSON(message)
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return []byte(`{}`)
	}
	return data
}

// workerChannel is the worker's loopback listener for the service proxy. The
// endpoint file appears only while the worker is alive.
type workerChannel struct {
	server   *http.Server
	listener net.Listener
	path     string
}

// listenWorkerChannel binds 127.0.0.1:0, generates the random bearer token, and
// publishes <data-dir>/launches/<id>.endpoint for the service to read.
func listenWorkerChannel(b *Bridge, specPath string) (*workerChannel, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("无法监听网页终端通道：%w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("无法生成网页终端凭据：%w", err)
	}
	token := hex.EncodeToString(random)
	record, err := json.Marshal(endpoint{Address: listener.Addr().String(), Token: token})
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	path := endpointPathFor(specPath)
	if err := writeAtomic(path, record); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("无法写入网页终端通道信息：%w", err)
	}

	handler := http.NewServeMux()
	handler.HandleFunc("/terminal", func(w http.ResponseWriter, r *http.Request) {
		// The service is the only legitimate client: random bearer token, no
		// browser Origin. A page can never reach the worker directly.
		authorized := subtle.ConstantTimeCompare(
			[]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1
		if r.Method != http.MethodGet || r.Header.Get("Origin") != "" || !authorized {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		b.ServeHTTP(w, r)
	})
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: handler}
	go func() { _ = server.Serve(listener) }()
	return &workerChannel{server: server, listener: listener, path: path}, nil
}

// Close stops the loopback listener and removes the endpoint record. It never
// touches the PTY or the Agent process.
func (c *workerChannel) Close() {
	_ = c.server.Close()
	_ = c.listener.Close()
	_ = os.Remove(c.path)
}

// Connect resolves one locally registered launch to its worker channel. It is
// the service-side seam used by the HTTP WebSocket route; arbitrary proxy
// destinations are impossible because only <data-dir>/launches records are
// accepted and the address must be loopback.
//
// The launch record is validated here, but its writable field is not a gate:
// ticket #10 makes the running worker authoritative, and the proxy learns the
// live mode from the worker's first mode frame.
func (m *Manager) Connect(ctx context.Context, id string) (*websocket.Conn, error) {
	if !validLaunchID(id) {
		return nil, launchf("无效的终端 ID")
	}
	base := filepath.Join(m.Dir, "launches", id)
	specData, err := os.ReadFile(base + ".json")
	if err != nil {
		return nil, launchf("终端尚未就绪或已退出，请刷新后重试")
	}
	var spec Spec
	if err := json.Unmarshal(specData, &spec); err != nil {
		return nil, launchf("终端启动登记已损坏，请重新打开会话")
	}
	if spec.ID != id {
		return nil, launchf("终端启动登记与请求的终端不一致")
	}
	endpointData, err := os.ReadFile(base + ".endpoint")
	if err != nil {
		return nil, launchf("终端尚未就绪或已退出，请刷新后重试")
	}
	var ep endpoint
	if err := json.Unmarshal(endpointData, &ep); err != nil {
		return nil, launchf("终端连接信息已损坏，请重新打开会话")
	}
	host, port, err := net.SplitHostPort(ep.Address)
	if err != nil || host != "127.0.0.1" || port == "" {
		return nil, launchf("终端连接地址不是本机回环地址")
	}
	if ep.Token == "" {
		return nil, launchf("终端连接凭据缺失，请重新打开会话")
	}
	conn, _, err := websocket.Dial(ctx, "ws://"+ep.Address+"/terminal", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + ep.Token}},
	})
	if err != nil {
		return nil, launchf("无法连接终端 Worker：%v", err)
	}
	return conn, nil
}

// validLaunchID accepts only the 32 lowercase hex characters Manager.Launch
// generates, so path traversal cannot select another file.
func validLaunchID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// proxyMode is the service-side view of one browser's writability. The service
// starts closed and only opens after the worker's authoritative mode frame, so
// input can never cross before an explicit enable; a read-only request closes it
// immediately, before the worker's confirmation round trip.
type proxyMode struct {
	mu       sync.Mutex
	canWrite bool
}

func (p *proxyMode) set(canWrite bool) {
	p.mu.Lock()
	p.canWrite = canWrite
	p.mu.Unlock()
}

func (p *proxyMode) writable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canWrite
}

// Proxy relays one browser WebSocket to the worker channel. Read-only is
// enforced here as well as in the worker: the service starts closed, follows the
// worker's per-browser mode frames, drops binary/JSON input unless this browser
// is the confirmed writer, and forwards mode and size requests so the worker can
// apply them.
func Proxy(w http.ResponseWriter, r *http.Request, upstream *websocket.Conn) {
	// A proxied WebSocket must not inherit the HTTP server's deadlines.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})

	down, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(maxClientFrame)
	upstream.SetReadLimit(maxServerFrame)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	mode := &proxyMode{}

	var writeMu sync.Mutex
	writeBrowser := func(kind websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		writeCtx, done := context.WithTimeout(ctx, writeTimeout)
		defer done()
		return down.Write(writeCtx, kind, data)
	}

	forward := func(kind websocket.MessageType, data []byte) error {
		writeCtx, done := context.WithTimeout(ctx, writeTimeout)
		defer done()
		return upstream.Write(writeCtx, kind, data)
	}

	// Worker -> browser: output and controls pass through unchanged. The mode
	// frame is parsed before it is forwarded so the gate is already in the
	// confirmed state when the browser observes it.
	go func() {
		defer cancel()
		for {
			kind, data, err := upstream.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageText && controlType(data) == "mode" {
				mode.set(modeAllowsWriting(data))
			}
			if writeBrowser(kind, data) != nil {
				return
			}
		}
	}()

	// Browser -> worker: input only crosses while the worker has confirmed this
	// browser as the writer. Mode and size requests always cross.
	for {
		kind, data, err := down.Read(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			if mode.writable() {
				if forward(kind, data) != nil {
					return
				}
			}
			continue
		}
		switch controlType(data) {
		case "mode":
			// Closing is safe to apply locally first: it must stop accepting
			// input immediately, even before the worker's broadcast returns.
			if !requestedWritable(data) {
				mode.set(false)
			}
			if forward(kind, data) != nil {
				return
			}
		case "input":
			if mode.writable() {
				if forward(kind, data) != nil {
					return
				}
			}
		case "size":
			if forward(kind, data) != nil {
				return
			}
		default:
			// Unknown control frames never reach the worker.
		}
	}
}

// modeAllowsWriting reads the worker's authoritative per-browser mode frame.
func modeAllowsWriting(data []byte) bool {
	var message struct {
		Type     string `json:"type"`
		Writable bool   `json:"writable"`
		Writer   bool   `json:"writer"`
	}
	if json.Unmarshal(data, &message) != nil || message.Type != "mode" {
		return false
	}
	return message.Writable && message.Writer
}

func requestedWritable(data []byte) bool {
	var message struct {
		Writable bool `json:"writable"`
	}
	if json.Unmarshal(data, &message) != nil {
		return false
	}
	return message.Writable
}

func controlType(data []byte) string {
	var control struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &control) != nil {
		return ""
	}
	return control.Type
}
