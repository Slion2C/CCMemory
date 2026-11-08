package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/auth"
	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
	"github.com/coder/websocket"
)

func streamAuthFixture(t *testing.T) (*auth.Authenticator, auth.IssuedAccessToken, string, auth.AuthPrincipal) {
	t.Helper()
	a := auth.NewAuthenticator(testsupport.OpenAuthStore(t), "admin")
	issued, err := a.IssueAccessToken(context.Background(), "stream", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	cookie, principal, err := a.LoginToken(context.Background(), issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	return a, issued, cookie, principal
}

func streamRequest(principal auth.AuthPrincipal, raw string, bearer bool) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7433/api/events", nil)
	if bearer {
		r.Header.Set("Authorization", "Bearer "+raw)
	} else {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: raw})
	}
	return r.WithContext(auth.WithPrincipal(r.Context(), principal))
}

func streamWait(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream lifecycle did not finish")
	}
}

func TestStreamAuthorizationParentRevokeClosesCookieAndBearer(t *testing.T) {
	for _, bearer := range []bool{false, true} {
		t.Run(map[bool]string{false: "cookie", true: "bearer"}[bearer], func(t *testing.T) {
			a, issued, cookie, principal := streamAuthFixture(t)
			server := &Server{Auth: a}
			closed := make(chan struct{})
			guard, err := server.newStreamAuthorization(streamRequest(principal, cookie, bearer), func() { close(closed) }, time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			defer guard.Stop()
			if err := a.RevokeAccessToken(context.Background(), issued.Metadata.ID); err != nil {
				t.Fatal(err)
			}
			streamWait(t, guard.Context().Done())
			streamWait(t, closed)
			if guard.Check() {
				t.Fatal("revoked stream passed synchronous reauthorization")
			}
			guard.Stop()
			streamWait(t, guard.done)
		})
	}
}

func TestStreamAuthorizationInitialCheckRejectsBeforeStreaming(t *testing.T) {
	a, issued, cookie, principal := streamAuthFixture(t)
	if err := a.RevokeAccessToken(context.Background(), issued.Metadata.ID); err != nil {
		t.Fatal(err)
	}
	server := &Server{Auth: a}
	guard, err := server.newStreamAuthorization(streamRequest(principal, cookie, false), nil, time.Hour)
	if err == nil || guard != nil {
		t.Fatal("initial revalidation accepted a stale admitted principal")
	}
}

type streamSwitchAuth struct {
	AuthService
	invalid atomic.Bool
	broken  atomic.Bool
	calls   atomic.Int64
}

func (a *streamSwitchAuth) Authenticate(ctx context.Context, raw string) (auth.AuthPrincipal, error) {
	a.calls.Add(1)
	if a.broken.Load() {
		return auth.AuthPrincipal{}, errors.New("simulated auth storage failure")
	}
	if a.invalid.Load() {
		// Models Authenticate's expired-token result without sleeping for TTL.
		return auth.AuthPrincipal{}, nil
	}
	return a.AuthService.Authenticate(ctx, raw)
}

func TestStreamAuthorizationExpiredOrFailedLookupIsFailClosed(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "expired", true: "lookup-error"}[broken], func(t *testing.T) {
			a, _, cookie, principal := streamAuthFixture(t)
			service := &streamSwitchAuth{AuthService: a}
			guard, err := (&Server{Auth: service}).newStreamAuthorization(streamRequest(principal, cookie, false), nil, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			defer guard.Stop()
			if broken {
				service.broken.Store(true)
			} else {
				service.invalid.Store(true)
			}
			if guard.Check() || guard.Context().Err() == nil {
				t.Fatal("invalid lookup left stream authorized")
			}
		})
	}
}

type streamBlockingAuth struct {
	AuthService
	hold    atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int64
}

func (a *streamBlockingAuth) Authenticate(ctx context.Context, raw string) (auth.AuthPrincipal, error) {
	a.calls.Add(1)
	if a.hold.Load() {
		a.once.Do(func() { close(a.entered) })
		<-a.release
	}
	return a.AuthService.Authenticate(ctx, raw)
}

func TestStreamStopJoinsAnInFlightUncancelledAuthQuery(t *testing.T) {
	a, _, cookie, principal := streamAuthFixture(t)
	service := &streamBlockingAuth{AuthService: a, entered: make(chan struct{}), release: make(chan struct{})}
	var interrupts atomic.Int64
	guard, err := (&Server{Auth: service}).newStreamAuthorization(streamRequest(principal, cookie, false), func() { interrupts.Add(1) }, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(service.release) }) }
	defer func() { unblock(); guard.Stop() }()
	service.hold.Store(true)
	streamWait(t, service.entered)
	finished := make(chan struct{})
	go func() { guard.Stop(); close(finished) }()
	select {
	case <-finished:
		t.Fatal("Stop returned while an auth lookup was still in flight")
	default:
	}
	unblock()
	streamWait(t, finished)
	before := service.calls.Load()
	if guard.Check() || service.calls.Load() != before || interrupts.Load() != 0 {
		t.Fatal("normal Stop queried auth again or invoked revocation hooks")
	}
}

func TestOriginalRequestCancellationSurvivesWithoutCancel(t *testing.T) {
	a, _, cookie, principal := streamAuthFixture(t)
	r := streamRequest(principal, cookie, false)
	original, cancel := context.WithCancel(r.Context())
	defer cancel()
	r = r.WithContext(context.WithoutCancel(withStreamRequestContext(original)))
	closed := make(chan struct{})
	guard, err := (&Server{Auth: a}).newStreamAuthorization(r, func() { close(closed) }, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Stop()
	cancel()
	streamWait(t, guard.Context().Done())
	streamWait(t, closed)
}

func TestLocalStreamStopDoesNotInvokeRevocationCallback(t *testing.T) {
	var calls atomic.Int64
	guard, err := (&Server{}).newStreamAuthorization(httptest.NewRequest(http.MethodGet, "/", nil), func() { calls.Add(1) }, time.Hour)
	if err != nil || !guard.Check() {
		t.Fatal("local mode unexpectedly required Hub authentication")
	}
	guard.Stop()
	if calls.Load() != 0 {
		t.Fatal("normal completion must not expire the keepalive write deadline")
	}
}

func TestCanceledQueuedFramesAndReadersWritersAreRejected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	watcher := &remoteWatcher{ctx: ctx, queue: make(chan remoteFrame, 1)}
	remoteEnqueue(watcher, remoteFrame{kind: websocket.MessageBinary, data: []byte("queued")})
	if len(watcher.queue) != 0 {
		t.Fatal("canceled watcher accepted queued output")
	}
	if err := remoteWrite(ctx, nil, remoteFrame{}); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled output reached a socket write")
	}
	reader := &streamReadSeeker{ctx: ctx, source: strings.NewReader("private")}
	if n, err := reader.Read(make([]byte, 8)); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatal("canceled reader disclosed data")
	}
	if _, err := reader.Seek(0, io.SeekStart); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled reader still sought")
	}
	recorder := httptest.NewRecorder()
	writer := &streamResponseWriter{ResponseWriter: recorder, ctx: ctx}
	writer.WriteHeader(http.StatusForbidden)
	if n, err := writer.Write([]byte("private")); n != 0 || !errors.Is(err, context.Canceled) || recorder.Body.Len() != 0 {
		t.Fatal("canceled response wrote queued bytes")
	}
}

func TestProxyReauthorizesEveryInputModeAndSizeBeforeForwarding(t *testing.T) {
	for _, frame := range []struct {
		name string
		kind websocket.MessageType
		data []byte
	}{
		{name: "binary", kind: websocket.MessageBinary, data: []byte("x")},
		{name: "input", kind: websocket.MessageText, data: wire.Encode(wire.InputFrame{Type: wire.FrameInput, Data: "eA=="})},
		{name: "mode", kind: websocket.MessageText, data: wire.EncodeModeFrame(true, true)},
		{name: "size", kind: websocket.MessageText, data: wire.EncodeSizeFrame(90, 30)},
	} {
		t.Run(frame.name, func(t *testing.T) {
			a, issued, cookie, principal := streamAuthFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			workerDone := make(chan struct{})
			forwarded := make(chan struct{}, 1)
			worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(workerDone)
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				if conn.Write(ctx, websocket.MessageText, wire.EncodeModeFrame(true, true)) != nil {
					return
				}
				if _, _, err := conn.Read(ctx); err == nil {
					forwarded <- struct{}{}
				}
			}))
			defer worker.Close()
			proxyDone := make(chan struct{})
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(proxyDone)
				r = r.WithContext(auth.WithPrincipal(r.Context(), principal))
				up, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(worker.URL, "http"), nil)
				if err != nil {
					return
				}
				defer up.CloseNow()
				// An hour-long timer proves closure is from the frame's synchronous
				// Check, not from a coincident one-second polling tick.
				guard, err := (&Server{Auth: a}).newStreamAuthorization(r, nil, time.Hour)
				if err != nil {
					return
				}
				defer guard.Stop()
				guard.OnRevoke(func() { up.CloseNow() })
				proxyAuthorized(w, r, up, guard, nil)
			}))
			defer proxy.Close()
			headers := http.Header{"Cookie": []string{(&http.Cookie{Name: sessionCookie, Value: cookie}).String()}}
			browser, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxy.URL, "http"), &websocket.DialOptions{HTTPHeader: headers})
			if err != nil {
				t.Fatal(err)
			}
			defer browser.CloseNow()
			if _, _, err := browser.Read(ctx); err != nil {
				t.Fatal("initial writable mode was not delivered")
			}
			if err := a.RevokeAccessToken(context.Background(), issued.Metadata.ID); err != nil {
				t.Fatal(err)
			}
			_ = browser.Write(ctx, frame.kind, frame.data)
			if _, _, err := browser.Read(ctx); err == nil {
				t.Fatal("revoked frame did not close browser transport")
			}
			streamWait(t, proxyDone)
			streamWait(t, workerDone)
			if len(forwarded) != 0 {
				t.Fatal("revoked browser frame crossed to the worker")
			}
		})
	}
}

type streamEventsFixture struct {
	events chan sessions.HubEvent
	closed chan struct{}
	once   sync.Once
}

func (f *streamEventsFixture) SubscribeEvents() (<-chan sessions.HubEvent, func()) {
	return f.events, func() { f.once.Do(func() { close(f.closed) }) }
}
func (*streamEventsFixture) LatestEventSeq(context.Context) (int64, error) { return 0, nil }
func (*streamEventsFixture) EventsAfter(context.Context, []string, int64) ([]sessions.HubEvent, error) {
	return nil, nil
}
func (*streamEventsFixture) AuthorizeEvent([]string, sessions.HubEvent) (bool, error) {
	return true, nil
}
func (f *streamEventsFixture) PublishEvent(event sessions.HubEvent) { f.events <- event }
func (*streamEventsFixture) EventRepoKey(string, string) string     { return "git:host/repo" }

type streamSignalWriter struct {
	*httptest.ResponseRecorder
	started chan struct{}
	once    sync.Once
}

func (w *streamSignalWriter) Write(body []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	return w.ResponseRecorder.Write(body)
}

func TestSSERevocationStopsEventsAndJoinsBeforeReturn(t *testing.T) {
	a, issued, cookie, principal := streamAuthFixture(t)
	events := &streamEventsFixture{events: make(chan sessions.HubEvent, 1), closed: make(chan struct{})}
	s := &Server{Auth: a, Events: events}
	writer := &streamSignalWriter{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{})}
	done := make(chan struct{})
	r := streamRequest(principal, cookie, false)
	ctx, cancel := context.WithCancel(r.Context())
	defer func() { cancel(); streamWait(t, done) }()
	go func() { defer close(done); s.events(writer, r.WithContext(ctx)) }()
	streamWait(t, writer.started)
	if err := a.RevokeAccessToken(context.Background(), issued.Metadata.ID); err != nil {
		t.Fatal(err)
	}
	events.events <- sessions.HubEvent{Seq: 1, EventType: "history"}
	streamWait(t, done)
	streamWait(t, events.closed)
	if strings.Contains(writer.Body.String(), "event: history") {
		t.Fatal("SSE delivered an event after parent revocation")
	}
}

type streamBlockingDownload struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func (f *streamBlockingDownload) Read(p []byte) (int, error) {
	f.startOnce.Do(func() { close(f.started) })
	<-f.release
	return copy(p, "private-download"), io.EOF
}
func (*streamBlockingDownload) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return int64(len("private-download")) + offset, nil
	}
	return offset, nil
}
func (f *streamBlockingDownload) Close() { f.closeOnce.Do(func() { close(f.release) }) }

func TestLongDownloadRevocationClosesReaderWithoutAppendingErrors(t *testing.T) {
	a, issued, cookie, principal := streamAuthFixture(t)
	s := &Server{Auth: a}
	reader := &streamBlockingDownload{started: make(chan struct{}), release: make(chan struct{})}
	defer reader.Close()
	writer := httptest.NewRecorder()
	writer.Header().Set("Content-Type", "application/octet-stream")
	done := make(chan struct{})
	defer func() { reader.Close(); streamWait(t, done) }()
	go func() {
		defer close(done)
		s.serveAuthenticatedContent(writer, streamRequest(principal, cookie, true), "blob", time.Time{}, reader, reader.Close)
	}()
	streamWait(t, reader.started)
	if err := a.RevokeAccessToken(context.Background(), issued.Metadata.ID); err != nil {
		t.Fatal(err)
	}
	streamWait(t, done)
	if writer.Body.Len() != 0 {
		t.Fatal("download emitted buffered content or an error body after revocation")
	}
}
