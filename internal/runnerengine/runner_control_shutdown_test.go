package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/platform/datalock"
)

type connEvent struct {
	remote string
	state  http.ConnState
}

// recordConnEvents returns a ConnState observer that never blocks net/http.
// An event is dropped only when the buffer is full, and the waiters then time out.
func recordConnEvents(events chan<- connEvent) func(net.Conn, http.ConnState) {
	return func(conn net.Conn, st http.ConnState) {
		select {
		case events <- connEvent{remote: conn.RemoteAddr().String(), state: st}:
		default:
		}
	}
}

// waitForConnStates blocks until every remote address has reported want.
// It waits on the observer channel, so it neither polls nor sleeps.
func waitForConnStates(t *testing.T, events <-chan connEvent, want http.ConnState, remotes []string) {
	t.Helper()
	pending := map[string]bool{}
	for _, remote := range remotes {
		pending[remote] = true
	}
	timeout := time.After(5 * time.Second)
	for len(pending) > 0 {
		select {
		case ev := <-events:
			if ev.state == want {
				delete(pending, ev.remote)
			}
		case <-timeout:
			t.Fatalf("connections never reached state %s: %v", want, pending)
		}
	}
}

// closeRecorder stands in for a connection. Only Close is called on it.
type closeRecorder struct {
	net.Conn
	closed atomic.Bool
}

func (r *closeRecorder) Close() error {
	r.closed.Store(true)
	return nil
}

// TestRunnerControlFinishDoesNotWaitForHalfOpenConnections is the regression for the
// 3s finish failure. Half-open sockets that never send a request must not hold
// Shutdown until ReadHeaderTimeout reclaims them.
func TestRunnerControlFinishDoesNotWaitForHalfOpenConnections(t *testing.T) {
	dir := t.TempDir()
	events := make(chan connEvent, 256)
	control, err := startRunnerControlWithHooks(dir, func() {}, runnerControlHooks{connState: recordConnEvents(events)})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Unlock(); _ = lock.Close() }()
	halfOpen := make([]net.Conn, 0, 4)
	remotes := make([]string, 0, 4)
	for range 4 {
		conn, dialErr := net.Dial("tcp4", control.endpoint.Address)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		defer conn.Close()
		halfOpen = append(halfOpen, conn)
		remotes = append(remotes, conn.LocalAddr().String())
	}
	// The server reports StateNew only after accepting each socket.
	waitForConnStates(t, events, http.StateNew, remotes)

	finished := make(chan error, 1)
	go func() { finished <- control.finish(nil) }()
	select {
	case finishErr := <-finished:
		if finishErr != nil {
			t.Fatalf("finish with half-open connections: %v", finishErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("finish waited on half-open connections instead of closing them")
	}

	// Shutdown returned, so the server must have closed each socket. A read that
	// times out here would mean the socket is still open.
	for _, conn := range halfOpen {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, readErr := conn.Read(make([]byte, 1))
		var netErr net.Error
		if readErr == nil || (errors.As(readErr, &netErr) && netErr.Timeout()) {
			t.Fatalf("half-open connection still open after finish: %v", readErr)
		}
	}
	waitForConnStates(t, events, http.StateClosed, remotes)
	control.connMu.Lock()
	retained := len(control.conns)
	control.connMu.Unlock()
	if retained != 0 {
		t.Fatalf("connection bookkeeping retained %d entries after close", retained)
	}
	// finish must not release the data lock; the caller releases it after finish.
	if other, acquireErr := datalock.Acquire(dir); acquireErr == nil {
		_ = other.Unlock()
		_ = other.Close()
		t.Fatal("finish released the data lock")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "runner", "control.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("control endpoint still published: %v", statErr)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runner", "exit.json"))
	if err != nil {
		t.Fatal(err)
	}
	var exit runnerExit
	if err = json.Unmarshal(raw, &exit); err != nil {
		t.Fatal(err)
	}
	if exit.Instance != control.endpoint.Instance || exit.Status != "stopped" {
		t.Fatalf("durable exit %+v", exit)
	}
}

func TestRunnerControlConnStateBookkeeping(t *testing.T) {
	c := &runnerControl{conns: map[net.Conn]http.ConnState{}}
	kept := &closeRecorder{}
	c.observeConn(kept, http.StateNew)
	c.observeConn(kept, http.StateActive)
	if kept.closed.Load() || c.conns[kept] != http.StateActive {
		t.Fatalf("active bookkeeping: closed=%v state=%v", kept.closed.Load(), c.conns[kept])
	}
	c.observeConn(kept, http.StateIdle)
	c.observeConn(kept, http.StateClosed)
	if _, ok := c.conns[kept]; ok {
		t.Fatal("closed connection kept in bookkeeping")
	}
	hijacked := &closeRecorder{}
	c.observeConn(hijacked, http.StateNew)
	c.observeConn(hijacked, http.StateHijacked)
	if _, ok := c.conns[hijacked]; ok || hijacked.closed.Load() {
		t.Fatal("hijacked connection kept in bookkeeping or closed by the control")
	}

	c.closeNewConns()
	late := &closeRecorder{}
	c.observeConn(late, http.StateNew)
	if !late.closed.Load() {
		t.Fatal("connection accepted after closing was not closed at once")
	}
	active := &closeRecorder{}
	c.observeConn(active, http.StateActive)
	if active.closed.Load() {
		t.Fatal("active connection closed while closing")
	}
}

type stopReply struct {
	status int
	body   []byte
	err    error
}

// postStopAsync sends an authenticated /stop from its own client without keep-alive.
func postStopAsync(ep runnerControlEndpoint) <-chan stopReply {
	replies := make(chan stopReply, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, "http://"+ep.Address+"/stop", nil)
		if err != nil {
			replies <- stopReply{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		res, err := client.Do(req)
		if err != nil {
			replies <- stopReply{err: err}
			return
		}
		body, readErr := io.ReadAll(io.LimitReader(res.Body, 4096))
		_ = res.Body.Close()
		replies <- stopReply{status: res.StatusCode, body: body, err: readErr}
	}()
	return replies
}

// stopInFlight starts a control and waits until an authenticated /stop has
// reached the handler and is waiting for finish.
func stopInFlight(t *testing.T, dir string) (*runnerControl, <-chan stopReply) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	control, err := startRunnerControl(dir, cancel)
	if err != nil {
		t.Fatal(err)
	}
	replies := postStopAsync(control.endpoint)
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("authenticated stop did not reach the runner")
	}
	return control, replies
}

func receiveStopReply(t *testing.T, replies <-chan stopReply) stopReply {
	t.Helper()
	select {
	case reply := <-replies:
		if reply.err != nil {
			t.Fatal(reply.err)
		}
		return reply
	case <-time.After(5 * time.Second):
		t.Fatal("stop reply never arrived")
	}
	return stopReply{}
}

// TestRunnerControlAuthenticatedStopReturnsConfirmedExit covers an active
// authenticated stop: the reply must come only after finish, carry the instance
// and status, and leave the endpoint unpublished.
func TestRunnerControlAuthenticatedStopReturnsConfirmedExit(t *testing.T) {
	dir := t.TempDir()
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	control, replies := stopInFlight(t, dir)
	if err = control.finish(nil); err != nil {
		t.Fatalf("finish: %v", err)
	}
	_ = lock.Unlock()
	_ = lock.Close()
	reply := receiveStopReply(t, replies)
	if reply.status != http.StatusOK {
		t.Fatalf("stop status %d body %q", reply.status, reply.body)
	}
	if strings.Contains(string(reply.body), control.endpoint.Token) {
		t.Fatal("stop reply leaked the token")
	}
	var got runnerExit
	if err = json.Unmarshal(reply.body, &got); err != nil {
		t.Fatalf("stop reply is not an exit record: %v", err)
	}
	if got.Instance != control.endpoint.Instance || got.Status != "stopped" {
		t.Fatalf("stop reply %+v", got)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "runner", "control.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("control endpoint still published: %v", statErr)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runner", "exit.json"))
	if err != nil {
		t.Fatal(err)
	}
	var durable runnerExit
	if err = json.Unmarshal(raw, &durable); err != nil || durable.Instance != got.Instance || durable.Status != "stopped" {
		t.Fatalf("durable exit %+v err %v", durable, err)
	}
}

// TestRunnerControlUnconfirmedStopStaysConflict keeps an unconfirmed exit from
// being reported as a clean stop.
func TestRunnerControlUnconfirmedStopStaysConflict(t *testing.T) {
	dir := t.TempDir()
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	control, replies := stopInFlight(t, dir)
	if err = control.finish(errors.New("worker did not stop")); err != nil {
		t.Fatalf("finish: %v", err)
	}
	_ = lock.Unlock()
	_ = lock.Close()
	reply := receiveStopReply(t, replies)
	if reply.status != http.StatusConflict {
		t.Fatalf("unconfirmed stop status %d body %q", reply.status, reply.body)
	}
	if strings.Contains(string(reply.body), `"status":"stopped"`) || strings.Contains(string(reply.body), control.endpoint.Token) {
		t.Fatalf("unconfirmed stop reported a clean stop: %q", reply.body)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runner", "exit.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"status":"unconfirmed"`) {
		t.Fatalf("durable exit is not unconfirmed: %s", raw)
	}
}

// TestRunnerControlReportsHandlerThatDoesNotDrain checks that a request still
// active at the bound makes finish return the actual failure instead of a clean
// stop. The /hold route exists only in this test, through the wrap hook.
func TestRunnerControlReportsHandlerThatDoesNotDrain(t *testing.T) {
	dir := t.TempDir()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	hooks := runnerControlHooks{wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hold" {
				entered <- struct{}{}
				<-release
				return
			}
			next.ServeHTTP(w, r)
		})
	}}
	control, err := startRunnerControlWithHooks(dir, func() {}, hooks)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		res, getErr := http.Get("http://" + control.endpoint.Address + "/hold")
		if getErr == nil {
			_ = res.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("hold request never reached the handler")
	}
	err = control.finish(nil)
	if err == nil || !strings.Contains(err.Error(), "1 active") {
		t.Fatalf("finish with a stuck active request returned %v", err)
	}
}
