package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

func readBrowserFrame(t *testing.T, c *websocket.Conn) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	k, b, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return k, b
}

func TestRemoteTerminalRequiresExplicitInputAndFencesOldRun(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_remote25", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	r := sessions.Run{ID: "remote-run", DeviceID: "dev_remote25", RuntimeID: "rt-dev_remote25", NativeKey: "claude:remote"}
	e, err := srv.Executions.Apply(context.Background(), "remote", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	_, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	up := dial("/api/hub/executions/remote/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	// Relay readiness is acknowledged only after validating the current run.
	readBrowserFrame(t, up)
	down := dial("/api/hub/executions/remote/terminal", headerCookie(admin))
	defer down.CloseNow()
	_, mode := readBrowserFrame(t, down)
	if wire.ModeAllowsWriting(mode) {
		t.Fatal("terminal writable on attach")
	}
	readBrowserFrame(t, down)
	readBrowserFrame(t, down)
	if err = down.Write(context.Background(), websocket.MessageBinary, []byte("forbidden")); err != nil {
		t.Fatal(err)
	}
	if err = up.Write(context.Background(), websocket.MessageBinary, []byte("visible-output")); err != nil {
		t.Fatal(err)
	}
	_, out := readBrowserFrame(t, down)
	if string(out) != "visible-output" {
		t.Fatalf("output %s", out)
	}
	if err = down.Write(context.Background(), websocket.MessageText, []byte(`{"type":"mode","writable":true}`)); err != nil {
		t.Fatal(err)
	}
	_, mode = readBrowserFrame(t, down)
	if !wire.ModeAllowsWriting(mode) {
		t.Fatalf("no input lease: %s", mode)
	}
	down.Write(context.Background(), websocket.MessageBinary, []byte{3})
	kind, input := readBrowserFrame(t, up)
	if kind != websocket.MessageBinary || string(input) != string([]byte{3}) {
		t.Fatalf("unexpected input %q", input)
	}
	_, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err = down.Read(ctx); err == nil {
		t.Fatal("unknown run retained remote control")
	}
}
