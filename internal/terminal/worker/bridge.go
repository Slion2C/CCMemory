package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/protocol/hook"
	terminalwire "agentrepo/internal/protocol/terminal"
	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"

	"github.com/aymanbagabas/go-pty"
	"github.com/coder/websocket"
)

// The frame shapes, bounds and replay caveat live in protocol.go, the single Go
// source shared with the worker and the service proxy. Only the bridge's local
// queue/write policy remains here.
const (
	// clientQueue bounds each browser's pending output. A full queue disconnects
	// that browser instead of blocking the Agent or the native console.
	clientQueue = 32
	// writeTimeout bounds one WebSocket write; a client that cannot take a frame
	// in this window is treated as slow.
)

// frame is one queued browser delivery. Only binary output flows through the
// queue; handshake and control frames are written directly.
type frame struct {
	kind websocket.MessageType
	data []byte
}

// bridgeClient is one browser watching the shared PTY.
type bridgeClient struct {
	id      string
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
	timeout, done := context.WithTimeout(ctx, terminalwire.WriteTimeout)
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
	deliveries map[string]inputDelivery // guarded by inputMu; never evict dedup keys
	mu         sync.Mutex
	inputMu    sync.Mutex
	lastInput  time.Time // protected by inputMu
	paused     bool      // protected by inputMu; irreversible for this worker
	pty        pty.Pty
	ring       []byte
	total      int64
	clients    map[*bridgeClient]struct{}
	cols       int
	rows       int
	writable   bool
	writer     *bridgeClient
	nextSeq    int64
	closed     bool
	activity   string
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
		b.enqueueControlLocked(client, terminalwire.EncodeModeFrameWithHolder(b.writable, writer, client.id))
	}
}

// broadcastSizeLocked reports the applied PTY size to every browser.
func (b *Bridge) broadcastSizeLocked() {
	size := terminalwire.EncodeSizeFrame(b.cols, b.rows)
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
	if b.paused {
		return 0, fmt.Errorf("执行正在停止，输入已关闭")
	}
	b.lastInput = time.Now()
	return b.pty.Write(p)
}

// resize clamps, applies and broadcasts an explicit browser size. It is the
// only path that changes the shared PTY size from the web side; the native
// console does not resize it automatically either.
func (b *Bridge) resize(cols, rows int) {
	cols, rows = terminalwire.ClampSize(cols, rows)
	b.mu.Lock()
	if b.closed || (b.cols == cols && b.rows == rows) {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()

	// Serialize with PTY writes so the new size is in effect before the next
	// input frame reaches the console.
	b.inputMu.Lock()
	if b.paused {
		b.inputMu.Unlock()
		return
	}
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

// Write records output in the rolling replay window and fans it out. It never
// blocks on a browser: a full queue disconnects that browser. The Agent and the
// native console are unaffected.
func (b *Bridge) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.total += int64(len(p))
	b.ring = append(b.ring, p...)
	if len(b.ring) > 2*terminalwire.ReplayLimit {
		b.ring = append(b.ring[:0], b.ring[len(b.ring)-terminalwire.ReplayLimit:]...)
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
	start := len(b.ring) - terminalwire.ReplayLimit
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
	conn.SetReadLimit(terminalwire.MaxClientFrame)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clientRandom := make([]byte, 16)
	if _, err := rand.Read(clientRandom); err != nil {
		return
	}
	client := &bridgeClient{
		id:     hex.EncodeToString(clientRandom),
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
		{kind: websocket.MessageText, data: terminalwire.EncodeModeFrameWithHolder(writable, writer, client.id)},
		{kind: websocket.MessageText, data: terminalwire.EncodeSizeFrame(cols, rows)},
		{kind: websocket.MessageText, data: terminalwire.EncodeReplayFrame(len(replay), dropped)},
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
// changes and then follow the broadcast state. Payloads are decoded into the
// typed frames from protocol.go; unknown types are ignored.
func (b *Bridge) control(client *bridgeClient, data []byte) {
	switch terminalwire.ControlType(data) {
	case terminalwire.FrameMode:
		var message terminalwire.ModeFrame
		if json.Unmarshal(data, &message) != nil {
			return
		}
		b.inputMu.Lock()
		b.mu.Lock()
		b.setWritableLocked(message.Writable, client)
		b.mu.Unlock()
		b.inputMu.Unlock()
	case terminalwire.FrameInput:
		var message terminalwire.InputFrame
		if json.Unmarshal(data, &message) != nil {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(message.Data)
		if err != nil {
			return
		}
		b.input(client, raw)
	case terminalwire.FrameSize:
		var message terminalwire.SizeFrame
		if json.Unmarshal(data, &message) != nil {
			return
		}
		b.resize(message.Cols, message.Rows)
	}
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
func listenWorkerChannel(b *Bridge, specPath string, onHook func(hook.Payload)) (*workerChannel, terminal.WorkerEndpoint, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, terminal.WorkerEndpoint{}, fmt.Errorf("无法监听网页终端通道：%w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		_ = listener.Close()
		return nil, terminal.WorkerEndpoint{}, fmt.Errorf("无法生成网页终端凭据：%w", err)
	}
	token := hex.EncodeToString(random)
	path := records.EndpointPathFor(specPath)
	endpoint := terminal.WorkerEndpoint{Address: listener.Addr().String(), Token: token}
	if err := records.Write(path, endpoint); err != nil {
		_ = listener.Close()
		return nil, terminal.WorkerEndpoint{}, fmt.Errorf("无法写入网页终端通道信息：%w", err)
	}

	handler := http.NewServeMux()
	handler.HandleFunc("POST /hook", hookHandler(token, func(payload hook.Payload) {
		if activity := payload.Activity(); activity != "" {
			// Approval transitions share the PTY input lock so a prompt cannot
			// pass an older activity check after this hook has been accepted.
			b.inputMu.Lock()
			b.mu.Lock()
			b.activity = activity
			b.mu.Unlock()
			b.inputMu.Unlock()
		}
		if onHook != nil {
			onHook(payload)
		}
	}))
	handler.HandleFunc("POST /input", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "forbidden", 403)
			return
		}
		var q struct {
			ID          string `json:"id"`
			Kind        string `json:"kind,omitempty"`
			Text        string `json:"text"`
			Managed     bool   `json:"managed,omitempty"`
			InputHolder string `json:"inputHolder,omitempty"`
			SubmitEnter bool   `json:"submitEnter,omitempty"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&q) != nil || q.ID == "" || len(q.ID) > 128 || (len(q.Text) == 0 && q.Kind != "interrupt") || len(q.Text) > 64<<10 || (q.Kind != "" && q.Kind != "prompt" && q.Kind != "interrupt") {
			http.Error(w, "invalid input", 400)
			return
		}
		b.inputMu.Lock()
		defer b.inputMu.Unlock()
		if b.paused {
			http.Error(w, "input closed", 409)
			return
		}
		var digest [32]byte
		if q.Kind != "" || q.SubmitEnter {
			digestInput := q.Kind + "\x00" + q.Text
			if q.SubmitEnter {
				digestInput += "\x00submit"
			}
			digest = sha256.Sum256([]byte(digestInput))
		} else {
			digest = sha256.Sum256([]byte(q.Text))
		}
		if old, ok := b.deliveries[q.ID]; ok {
			if old.hash != digest || !old.done {
				http.Error(w, "input outcome unknown", 409)
				return
			}
			w.WriteHeader(204)
			return
		}
		// GUI writes and mode changes share inputMu, and chat shares the exact
		// same single-writer lease as the browser terminal: read-only sessions and
		// non-holding windows are rejected identically. Legacy Runner deliveries
		// retain their existing receipt semantics.
		if q.Managed {
			b.mu.Lock()
			closed := b.closed
			writable := b.writable
			hasWriter := b.writer != nil
			matchesHolder := b.writer != nil && q.InputHolder != "" &&
				subtle.ConstantTimeCompare([]byte(b.writer.id), []byte(q.InputHolder)) == 1
			b.mu.Unlock()
			if closed {
				http.Error(w, "原生终端已退出，请重新打开会话", http.StatusConflict)
				return
			}
			if !writable || !hasWriter {
				http.Error(w, "当前为只读模式，请先开启网页输入后再发送", http.StatusConflict)
				return
			}
			if !matchesHolder {
				http.Error(w, "另一个窗口正在输入，当前窗口未持有输入锁", http.StatusConflict)
				return
			}
		}
		if q.Kind == "prompt" {
			// Keep approval gating and paste-mode selection beside the write,
			// under the same input lock. A delivered receipt above remains a
			// success even if the Agent subsequently enters approval mode.
			b.mu.Lock()
			approval := b.activity == "awaiting_approval"
			bpOn := bytes.LastIndex(b.ring, []byte("\x1b[?2004h"))
			bpOff := bytes.LastIndex(b.ring, []byte("\x1b[?2004l"))
			closed := b.closed
			b.mu.Unlock()
			if approval || closed {
				http.Error(w, "approval required or terminal closed", 409)
				return
			}
			q.Text = cleanChatPrompt(q.Text)
			if strings.TrimSpace(q.Text) == "" || len(q.Text) > 60<<10 {
				http.Error(w, "invalid prompt", 400)
				return
			}
			if bpOn >= 0 && bpOn > bpOff {
				q.Text = "\x1b[200~" + q.Text + "\x1b[201~"
				q.SubmitEnter = true
			} else {
				q.Text = strings.ReplaceAll(q.Text, "\n", "\r")
				q.SubmitEnter = true
			}
		} else if q.Kind == "interrupt" {
			q.Text = "\x03"
			q.SubmitEnter = false
		}
		if len(b.deliveries) >= 1024 {
			http.Error(w, "input receipt limit", 409)
			return
		}
		if b.deliveries == nil {
			b.deliveries = map[string]inputDelivery{}
		}
		b.deliveries[q.ID] = inputDelivery{hash: digest}
		b.lastInput = time.Now()
		n, err := b.pty.Write([]byte(q.Text))
		if err != nil || n != len(q.Text) {
			http.Error(w, "input outcome unknown", 409)
			return
		}
		if q.SubmitEnter {
			// Codex buffers fast input bursts to distinguish a paste from Enter.
			// An Enter 15ms after the paste was swallowed into the draft in the
			// real TUI. Let the paste settle before sending the submit key.
			time.Sleep(300 * time.Millisecond)
			b.lastInput = time.Now()
			if en, eerr := b.pty.Write([]byte("\r")); eerr != nil || en != 1 {
				http.Error(w, "input outcome unknown", 409)
				return
			}
		}
		b.deliveries[q.ID] = inputDelivery{hash: digest, done: true}
		w.WriteHeader(204)
	})
	// Hold the common PTY input lock only while the authenticated request is alive.
	// A disconnected Runner releases the gate without re-opening a stopped worker.
	handler.HandleFunc("POST /checkpoint-gate", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "forbidden", 403)
			return
		}
		if !b.inputMu.TryLock() {
			http.Error(w, "input busy", 409)
			return
		}
		defer b.inputMu.Unlock()
		if b.paused || time.Since(b.lastInput) < 2*time.Second {
			http.Error(w, "input busy", 409)
			return
		}
		w.WriteHeader(200)
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(12 * time.Second):
		}
	})
	handler.HandleFunc("POST /pause", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "forbidden", 403)
			return
		}
		b.inputMu.Lock()
		b.paused = true
		b.inputMu.Unlock()
		b.mu.Lock()
		b.setWritableLocked(false, nil)
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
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
	return &workerChannel{server: server, listener: listener, path: path}, endpoint, nil
}

// Close stops the loopback listener and removes the endpoint record. It never
// touches the PTY or the Agent process.
func (c *workerChannel) Close() {
	_ = c.server.Close()
	_ = c.listener.Close()
	_ = os.Remove(c.path)
}
