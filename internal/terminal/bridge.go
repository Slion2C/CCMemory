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
	// maxClientFrame bounds browser-to-service frames (paste is handled by
	// ticket #10 with explicit fragmentation).
	maxClientFrame = 64 << 10
	// maxServerFrame leaves room for a full 1 MiB replay plus control frames.
	maxServerFrame = 2 << 20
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
}

func (c *bridgeClient) write(ctx context.Context, f frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	timeout, done := context.WithTimeout(ctx, writeTimeout)
	defer done()
	return c.conn.Write(timeout, f.kind, f.data)
}

// Bridge fans the single PTY output stream out to browsers, keeps the rolling
// replay window, and gates input. It is the worker side of the ticket #9
// protocol; the service proxies to it over loopback.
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

// Writable reports the current protocol mode. Ticket #9 keeps it false; ticket
// #10 adds the explicit enable switch that flips it.
func (b *Bridge) Writable() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.writable
}

// SetWritable is the ticket #10 seam: an explicit, server-side enable switch.
// Ticket #9 never calls it with true.
func (b *Bridge) SetWritable(writable bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writable = writable
}

// WriteInput writes to the shared PTY under the same lock the native console
// input uses, so native and (future) browser input cannot interleave bytes.
func (b *Bridge) WriteInput(p []byte) (int, error) {
	b.inputMu.Lock()
	defer b.inputMu.Unlock()
	return b.pty.Write(p)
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
	b.clients[client] = struct{}{}
	replay := b.recentLocked()
	dropped := b.total - int64(len(replay))
	writable, cols, rows := b.writable, b.cols, b.rows
	b.mu.Unlock()

	initial := []frame{
		{kind: websocket.MessageText, data: modeFrame(writable, readOnlyReason(writable))},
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
			b.input(data)
			continue
		}
		b.control(client, ctx, data)
	}

	b.remove(client)
	cancel()
	<-writerDone
}

// input applies the protocol-level read-only gate to binary input frames.
func (b *Bridge) input(data []byte) {
	if !b.Writable() {
		return
	}
	_, _ = b.WriteInput(data)
}

// control handles the designed JSON control frames. Ticket #9 exposes mode and
// size but keeps both ineffective: mode cannot be enabled and size is not
// enforced (that is ticket #10).
func (b *Bridge) control(client *bridgeClient, ctx context.Context, data []byte) {
	var message struct {
		Type     string `json:"type"`
		Writable bool   `json:"writable"`
		Data     string `json:"data"`
	}
	if json.Unmarshal(data, &message) != nil {
		return
	}
	switch message.Type {
	case "mode":
		// Authoritative answer: the browser may not enable writing in #9.
		writable := b.Writable()
		_ = client.write(ctx, frame{kind: websocket.MessageText, data: modeFrame(writable, readOnlyReason(writable))})
	case "input":
		if !b.Writable() {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(message.Data)
		if err != nil {
			return
		}
		_, _ = b.WriteInput(raw)
	case "size":
		// Size enforcement arrives with ticket #10. The frame is accepted by the
		// protocol but never resizes the shared PTY from a browser in #9.
	}
}

func readOnlyReason(writable bool) string {
	if writable {
		return ""
	}
	return "网页终端当前为只读模式，输入会被丢弃；开启输入属于后续工单"
}

func modeFrame(writable bool, reason string) []byte {
	message := map[string]any{"type": "mode", "writable": writable}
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
func (m *Manager) Connect(ctx context.Context, id string) (*websocket.Conn, bool, error) {
	if !validLaunchID(id) {
		return nil, false, launchf("无效的终端 ID")
	}
	base := filepath.Join(m.Dir, "launches", id)
	specData, err := os.ReadFile(base + ".json")
	if err != nil {
		return nil, false, launchf("终端尚未就绪或已退出，请刷新后重试")
	}
	var spec Spec
	if err := json.Unmarshal(specData, &spec); err != nil {
		return nil, false, launchf("终端启动登记已损坏，请重新打开会话")
	}
	endpointData, err := os.ReadFile(base + ".endpoint")
	if err != nil {
		return nil, false, launchf("终端尚未就绪或已退出，请刷新后重试")
	}
	var ep endpoint
	if err := json.Unmarshal(endpointData, &ep); err != nil {
		return nil, false, launchf("终端连接信息已损坏，请重新打开会话")
	}
	host, port, err := net.SplitHostPort(ep.Address)
	if err != nil || host != "127.0.0.1" || port == "" {
		return nil, false, launchf("终端连接地址不是本机回环地址")
	}
	if ep.Token == "" {
		return nil, false, launchf("终端连接凭据缺失，请重新打开会话")
	}
	conn, _, err := websocket.Dial(ctx, "ws://"+ep.Address+"/terminal", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + ep.Token}},
	})
	if err != nil {
		return nil, false, launchf("无法连接终端 Worker：%v", err)
	}
	return conn, spec.Writable, nil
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

// Proxy relays one browser WebSocket to the worker channel. When the launch is
// read-only the service enforces it independently of the worker: binary frames
// and JSON input frames never cross, and mode requests get an authoritative
// read-only answer. Size requests are forwarded for ticket #10.
func Proxy(w http.ResponseWriter, r *http.Request, upstream *websocket.Conn, writable bool) {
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

	var writeMu sync.Mutex
	writeBrowser := func(kind websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		writeCtx, done := context.WithTimeout(ctx, writeTimeout)
		defer done()
		return down.Write(writeCtx, kind, data)
	}

	// Worker -> browser: output and controls pass through unchanged.
	go func() {
		defer cancel()
		for {
			kind, data, err := upstream.Read(ctx)
			if err != nil {
				return
			}
			if writeBrowser(kind, data) != nil {
				return
			}
		}
	}()

	// Browser -> worker: read-only launches only forward the size control.
	for {
		kind, data, err := down.Read(ctx)
		if err != nil {
			return
		}
		if !writable {
			if kind == websocket.MessageBinary {
				// Protocol-level read-only: raw input never crosses the service.
				continue
			}
			switch controlType(data) {
			case "mode":
				_ = writeBrowser(websocket.MessageText, modeFrame(false, readOnlyReason(false)))
				continue
			case "input":
				continue
			case "size":
				// Forwarded below; enforcement belongs to ticket #10.
			default:
				continue
			}
		}
		writeCtx, done := context.WithTimeout(ctx, writeTimeout)
		err = upstream.Write(writeCtx, kind, data)
		done()
		if err != nil {
			return
		}
	}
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
