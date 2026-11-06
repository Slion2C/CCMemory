package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	devices "agentrepo/internal/devices"

	"github.com/coder/websocket"
)

func TestShutdownWaitsForRunnerHandler(t *testing.T) {
	srv, conn := silentRunner(t)
	hold := make(chan struct{})
	entered := make(chan struct{})
	srv.afterRunner = func() {
		close(entered)
		<-hold
	}
	finished := make(chan struct{})
	go func() {
		srv.WaitRunners()
		close(finished)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("runner handler did not exit the read loop")
	}
	select {
	case <-finished:
		t.Fatal("shutdown finished while the runner handler was still running")
	case <-time.After(200 * time.Millisecond):
	}
	close(hold)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not observe the runner handler exiting")
	}
	_ = conn.CloseNow()
}

func TestRunnerHandlerDoesNotRegisterAfterClose(t *testing.T) {
	srv, conn := silentRunner(t)
	_ = conn.CloseNow()
	srv.WaitRunners()

	entered := make(chan struct{})
	srv.afterRunner = func() { close(entered) }
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/hub/runner/ws", nil)
	req.Host = "127.0.0.1:7433"
	finished := make(chan struct{})
	go func() {
		srv.runnerSocket(rec, req)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("runner handler registered after shutdown and did not return")
	}
	select {
	case <-entered:
		t.Fatal("runner handler registered after shutdown")
	default:
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("late runner = %d %s", rec.Code, rec.Body.String())
	}
	done := make(chan struct{})
	go func() {
		srv.WaitRunners()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("rejected runner was still counted in the shutdown wait")
	}
}

func TestRevokeDropsSilentSocketsWithoutHandshake(t *testing.T) {
	srv, _, _, _, _ := newHubServer(t)
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev-silent01"
	token, err := srv.Devices.Pair(ctx, devices.PairInput{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt-silent01", Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	first := dialRunner(t, srv, token)
	second := dialRunner(t, srv, token)
	// Neither peer reads, so a graceful close handshake cannot finish.

	admin := loginAdmin(t, srv)
	started := time.Now()
	revoked := hubCall(t, srv, http.MethodPost, "/api/hub/devices/"+deviceID+"/revoke", "", "{}", "http://127.0.0.1:7433", headerCookie(admin))
	if revoked.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", revoked.Code, revoked.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("revoke waited %s for the close handshake", elapsed)
	}
	for _, conn := range []*websocket.Conn{first, second} {
		readCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _, err := conn.Read(readCtx)
		cancel()
		if err == nil {
			t.Fatal("silent socket stayed open after revoke")
		}
	}
}

func silentRunner(t *testing.T) (*Server, *websocket.Conn) {
	t.Helper()
	srv, _, _, _, _ := newHubServer(t)
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := srv.Devices.Pair(ctx, devices.PairInput{
		Token: pairing.Token, DeviceID: "dev-silent02", RuntimeID: "rt-silent02", Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, dialRunner(t, srv, token)
}

func dialRunner(t *testing.T, srv *Server, token string) *websocket.Conn {
	t.Helper()
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	host := strings.TrimPrefix(httpSrv.URL, "http://")
	srv.AllowedHosts[strings.ToLower(host)] = true
	conn, _, err := websocket.Dial(context.Background(), "ws://"+host+"/api/hub/runner/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}
