package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/auth"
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

// browserSocketOptions handles only the explicitly trusted same-host Serve
// rewrite: the external browser Origin differs from the backend loopback Host.
// HTTP origin validation remains authoritative. websocket's own validation stays
// enabled and receives only one exact configured host (literal pattern escaped).
func (s *Server) browserSocketOptions(r *http.Request) *websocket.AcceptOptions {
	if !s.TrustTailscaleServe || !s.trustedServeRequest(r) {
		return nil
	}
	if p, ok := auth.PrincipalFrom(r.Context()); ok && p.DeviceID != "" {
		return nil
	}
	values := r.Header.Values("Origin")
	if len(values) != 1 {
		return nil
	}
	raw := values[0]
	if raw == "" || raw != strings.TrimSpace(raw) || !s.originAllowed(r.Host, raw) {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	key, _, err := publicOrigin(raw)
	if err != nil || !s.PublicOrigins[key] || strings.ContainsAny(u.Host, "*?\\") {
		return nil
	}
	// OriginPatterns uses path.Match, not a literal comparison. Escape brackets
	// so a configured IPv6 authority cannot become a pattern character class.
	pattern := strings.NewReplacer("[", "\\[", "]", "\\]").Replace(u.Host)
	return &websocket.AcceptOptions{OriginPatterns: []string{pattern}}
}

// Proxy relays a local-mode browser WebSocket with websocket's default origin
// policy. Hub browser channels must use proxyBrowser for auth and Serve trust.
func Proxy(w http.ResponseWriter, r *http.Request, upstream *websocket.Conn) {
	proxyAuthorized(w, r, upstream, nil, nil)
}

// proxyBrowser keeps the exported local-mode Proxy compatible while Hub browser
// channels revalidate credentials. Closing this channel does not stop the Agent.
func (s *Server) proxyBrowser(w http.ResponseWriter, r *http.Request, upstream *websocket.Conn) {
	guard, err := s.startStreamAuthorization(r, nil)
	if err != nil {
		upstream.CloseNow()
		fail(w, http.StatusUnauthorized, "登录状态已失效")
		return
	}
	defer guard.Stop()
	guard.OnRevoke(func() { upstream.CloseNow() })
	proxyAuthorized(w, r, upstream, guard, s.browserSocketOptions(r))
}

func proxyAuthorized(w http.ResponseWriter, r *http.Request, upstream *websocket.Conn, guard *streamAuthorization, options *websocket.AcceptOptions) {
	// A proxied WebSocket must not inherit the HTTP server's deadlines.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})

	down, err := websocket.Accept(w, r, options)
	if err != nil {
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(terminalwire.MaxClientFrame)
	upstream.SetReadLimit(terminalwire.MaxServerFrame)

	parent := originalStreamContext(r.Context())
	if guard != nil {
		parent = guard.Context()
		guard.OnRevoke(func() { down.CloseNow() })
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	mode := &proxyMode{}

	var writeMu sync.Mutex
	writeBrowser := func(kind websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		writeCtx, done := context.WithTimeout(ctx, terminalwire.WriteTimeout)
		defer done()
		return down.Write(writeCtx, kind, data)
	}

	forward := func(kind websocket.MessageType, data []byte) error {
		if guard != nil && !guard.Check() {
			return errStreamAuthorization
		}
		if err := ctx.Err(); err != nil {
			return err
		}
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
