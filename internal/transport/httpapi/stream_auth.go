package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sync"
	"time"

	"agentrepo/internal/auth"
)

const streamAuthorizationInterval = time.Second

var errStreamAuthorization = errors.New("stream authorization is no longer valid")

type streamRequestContextKey struct{}

// withStreamRequestContext preserves transport cancellation before execution
// request tracking removes SQL cancellation. No token is stored in this value.
func withStreamRequestContext(ctx context.Context) context.Context {
	if _, ok := ctx.Value(streamRequestContextKey{}).(context.Context); ok {
		return ctx
	}
	return context.WithValue(ctx, streamRequestContextKey{}, ctx)
}

func originalStreamContext(ctx context.Context) context.Context {
	if original, ok := ctx.Value(streamRequestContextKey{}).(context.Context); ok {
		return original
	}
	return ctx
}

// streamAuthorization belongs to exactly one admitted handler. Stop must be
// deferred by that handler, so no auth query survives into SQLite shutdown.
// A blocked database can delay revocation: polling cadence is not a hard bound.
type streamAuthorization struct {
	ctx       context.Context
	cancel    context.CancelFunc
	check     func() bool
	checkMu   sync.Mutex
	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
	revokeMu  sync.Mutex
	revoked   bool
	interrupt []func()
}

func (s *Server) startStreamAuthorization(r *http.Request, interrupt func()) (*streamAuthorization, error) {
	return s.newStreamAuthorization(r, interrupt, streamAuthorizationInterval)
}

// The period parameter is private and lets authored tests exercise lifecycle
// cleanup without changing production's one-second revalidation policy.
func (s *Server) newStreamAuthorization(r *http.Request, interrupt func(), period time.Duration) (*streamAuthorization, error) {
	original := originalStreamContext(r.Context())
	// Retain the authenticated request values while the monitor below bridges
	// cancellation from the pre-WithoutCancel transport context.
	ctx, cancel := context.WithCancel(r.Context())
	if original.Err() != nil {
		cancel()
	}
	g := &streamAuthorization{ctx: ctx, cancel: cancel, stop: make(chan struct{}), done: make(chan struct{})}
	if interrupt != nil {
		g.interrupt = append(g.interrupt, interrupt)
	}
	g.check = func() bool { return true }
	if s.Auth != nil {
		expected, ok := auth.PrincipalFrom(r.Context())
		expected.AllowedRepos = append([]string(nil), expected.AllowedRepos...)
		token, _ := tokenFrom(r)
		if !ok || !expected.Authenticated || expected.ID == "" || token == "" {
			g.invalidate()
			close(g.done)
			return nil, errStreamAuthorization
		}
		// Do not cancel an in-flight SELECT with this pinned driver's cancellation
		// race. The handler cancels IO, then joins this monitor before DB close.
		queryCtx := context.WithoutCancel(r.Context())
		g.check = func() bool {
			var current auth.AuthPrincipal
			if expected.DeviceID != "" {
				if s.Devices == nil {
					return false
				}
				device, err := s.Devices.Authenticate(queryCtx, token)
				if err != nil {
					return false
				}
				current = auth.AuthPrincipal{ID: "device:" + device.ID, DeviceID: device.ID,
					AllowedRepos: device.AllowedRepos, Authenticated: true}
			} else {
				var err error
				current, err = s.Auth.Authenticate(queryCtx, token)
				if err != nil {
					return false
				}
			}
			return current.Authenticated && current.ID == expected.ID && current.DeviceID == expected.DeviceID &&
				current.Admin == expected.Admin && current.Kind == expected.Kind &&
				reflect.DeepEqual(current.AllowedRepos, expected.AllowedRepos)
		}
	}
	// Initial revalidation is synchronous, before upgrade or response body bytes.
	if !g.Check() {
		g.stopOnce.Do(func() { close(g.stop) })
		cancel()
		close(g.done)
		return nil, errStreamAuthorization
	}
	if period <= 0 {
		period = streamAuthorizationInterval
	}
	go func() {
		defer close(g.done)
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for {
			select {
			case <-g.stop:
				return
			case <-original.Done():
				g.invalidate()
				return
			case <-ticker.C:
				if !g.Check() {
					return
				}
			}
		}
	}()
	return g, nil
}

func (g *streamAuthorization) Context() context.Context { return g.ctx }

// Check serializes revalidation and fails closed on errors, identity changes or
// changed grants. Call it immediately before forwarding each browser WS frame.
func (g *streamAuthorization) Check() bool {
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	select {
	case <-g.stop:
		return false
	default:
	}
	if g.ctx.Err() != nil || !g.check() || g.ctx.Err() != nil {
		g.invalidate()
		return false
	}
	return true
}

func (g *streamAuthorization) invalidate() {
	select {
	case <-g.stop:
		return
	default:
	}
	g.revokeMu.Lock()
	if g.revoked {
		g.revokeMu.Unlock()
		return
	}
	g.revoked = true
	g.cancel()
	hooks := append([]func(){}, g.interrupt...)
	g.interrupt = nil
	g.revokeMu.Unlock()
	for _, hook := range hooks {
		hook()
	}
}

// OnRevoke also handles an upgrade/file opened concurrently with cancellation.
func (g *streamAuthorization) OnRevoke(interrupt func()) {
	g.revokeMu.Lock()
	if !g.revoked {
		g.interrupt = append(g.interrupt, interrupt)
		g.revokeMu.Unlock()
		return
	}
	g.revokeMu.Unlock()
	interrupt()
}

func (g *streamAuthorization) Stop() {
	g.stopOnce.Do(func() { close(g.stop) })
	g.cancel()
	<-g.done
	// Also join any synchronous per-frame Check still using the DB.
	g.checkMu.Lock()
	g.checkMu.Unlock()
}

type streamReadSeeker struct {
	ctx    context.Context
	source io.ReadSeeker
}

func (r *streamReadSeeker) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.source.Read(p)
	if canceled := r.ctx.Err(); canceled != nil {
		return 0, canceled
	}
	return n, err
}

func (r *streamReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	position, err := r.source.Seek(offset, whence)
	if canceled := r.ctx.Err(); canceled != nil {
		return 0, canceled
	}
	return position, err
}

type streamResponseWriter struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *streamResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *streamResponseWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}
func (w *streamResponseWriter) WriteHeader(status int) {
	if w.ctx.Err() == nil {
		w.ResponseWriter.WriteHeader(status)
	}
}

// serveAuthenticatedContent is used only after the endpoint-specific scope
// checks. ServeContent does not honor Context by itself: the guarded seeker and
// writer reject queued work, file close interrupts reads, and the expired write
// deadline releases a blocked response. No JSON error is appended after headers.
func (s *Server) serveAuthenticatedContent(w http.ResponseWriter, r *http.Request, name string, modified time.Time, source io.ReadSeeker, closeFile func()) {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	guard, err := s.startStreamAuthorization(r, nil)
	if err != nil {
		if closeFile != nil {
			closeFile()
		}
		fail(w, http.StatusUnauthorized, "登录状态已失效")
		return
	}
	defer guard.Stop()
	guard.OnRevoke(func() {
		_ = controller.SetWriteDeadline(time.Now())
		if closeFile != nil {
			closeFile()
		}
	})
	ctx := guard.Context()
	http.ServeContent(&streamResponseWriter{ResponseWriter: w, ctx: ctx}, r.WithContext(ctx), name, modified,
		&streamReadSeeker{ctx: ctx, source: source})
}
