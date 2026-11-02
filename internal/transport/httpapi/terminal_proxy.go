package httpapi

import (
	"context"
	"net/http"
	"sync"
	"time"

	terminalwire "agentrepo/internal/protocol/terminal"

	"github.com/coder/websocket"
)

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
	down.SetReadLimit(terminalwire.MaxClientFrame)
	upstream.SetReadLimit(terminalwire.MaxServerFrame)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	mode := &proxyMode{}

	var writeMu sync.Mutex
	writeBrowser := func(kind websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		writeCtx, done := context.WithTimeout(ctx, terminalwire.WriteTimeout)
		defer done()
		return down.Write(writeCtx, kind, data)
	}

	forward := func(kind websocket.MessageType, data []byte) error {
		writeCtx, done := context.WithTimeout(ctx, terminalwire.WriteTimeout)
		defer done()
		return upstream.Write(writeCtx, kind, data)
	}

	// Worker -> browser: output and controls pass through unchanged. The mode
	// frame is parsed before it is forwarded so the gate is already in the
	// confirmed state when the browser observes it.
	forwardDone := make(chan struct{})
	defer func() { cancel(); <-forwardDone }()
	go func() {
		defer close(forwardDone)
		defer cancel()
		for {
			kind, data, err := upstream.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageText && terminalwire.ControlType(data) == terminalwire.FrameMode {
				mode.set(terminalwire.ModeAllowsWriting(data))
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
		switch terminalwire.ControlType(data) {
		case terminalwire.FrameMode:
			// Closing is safe to apply locally first: it must stop accepting
			// input immediately, even before the worker's broadcast returns.
			if !terminalwire.RequestedWritable(data) {
				mode.set(false)
			}
			if forward(kind, data) != nil {
				return
			}
		case terminalwire.FrameInput:
			if mode.writable() {
				if forward(kind, data) != nil {
					return
				}
			}
		case terminalwire.FrameSize:
			if forward(kind, data) != nil {
				return
			}
		default:
			// Unknown control frames never reach the worker.
		}
	}
}
