package httpapi

import (
	"bytes"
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
	r := sessions.RunView{ID: "remote-run", DeviceID: "dev_remote25", RuntimeID: "rt-dev_remote25", NativeKey: "claude:remote"}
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
	// A size control is a viewport request, not input: a read-only attach must
	// still be able to fit the shared PTY when entering the terminal.
	sizeFrame := []byte(`{"type":"size","cols":80,"rows":24}`)
	if err = down.Write(context.Background(), websocket.MessageText, sizeFrame); err != nil {
		t.Fatal(err)
	}
	sizeKind, forwarded := readBrowserFrame(t, up)
	if sizeKind != websocket.MessageText || !bytes.Equal(forwarded, sizeFrame) {
		t.Fatalf("size control = %q", forwarded)
	}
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
	// A fresh observer gets exactly the bounded tail, not the whole stream.
	payload := bytes.Repeat([]byte("r"), wire.RemoteReplayLimit+256)
	copy(payload[len(payload)-8:], "tail-end")
	if err = up.Write(context.Background(), websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	down.SetReadLimit(wire.MaxServerFrame)
	readBrowserFrame(t, down) // Hub has consumed the full payload before attach.
	other := dial("/api/hub/executions/remote/terminal", headerCookie(admin))
	defer other.CloseNow()
	other.SetReadLimit(wire.MaxServerFrame)
	_, mode = readBrowserFrame(t, other)
	if wire.ModeAllowsWriting(mode) {
		t.Fatal("second observer inherited input lock")
	}
	readBrowserFrame(t, other)
	_, replay := readBrowserFrame(t, other)
	var marker wire.ReplayFrame
	if json.Unmarshal(replay, &marker) != nil || marker.Bytes != wire.RemoteReplayLimit || marker.Dropped != int64(len("visible-output")+256) {
		t.Fatalf("replay marker %s", replay)
	}
	_, replay = readBrowserFrame(t, other)
	if !bytes.Equal(replay, payload[len(payload)-wire.RemoteReplayLimit:]) {
		t.Fatal("replay did not retain exactly the relay tail budget")
	}
	other.Write(context.Background(), websocket.MessageText, []byte(`{"type":"mode","writable":true}`))
	_, mode = readBrowserFrame(t, other)
	if !wire.ModeAllowsWriting(mode) {
		t.Fatal("explicit takeover failed")
	}
	_, mode = readBrowserFrame(t, down)
	if wire.ModeAllowsWriting(mode) {
		t.Fatal("old browser retained input lock")
	}
	down.Write(context.Background(), websocket.MessageBinary, []byte("old-holder"))
	other.Write(context.Background(), websocket.MessageText, wire.EncodeSizeFrame(120, 40))
	_, input = readBrowserFrame(t, up)
	if wire.ControlType(input) != wire.FrameSize {
		t.Fatalf("old holder wrote instead of target resize: %q", input)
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
