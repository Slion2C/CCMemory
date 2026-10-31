package handler

import (
	"context"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/service/terminal"
)

// fakeWorkerTerminal is a stand-in for a launch worker's loopback channel. It
// records every frame the service forwards upstream so the test can prove the
// browser side is read-only and that only allowed control frames cross the
// service boundary.
func fakeWorkerTerminal(t *testing.T, token string, received chan<- string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"mode","writable":false}`))
		_ = conn.Write(ctx, websocket.MessageBinary, []byte("FAKE-OUTPUT"))
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			select {
			case received <- string(data):
			default:
			}
		}
	}))
}

func writeLaunchRegistry(t *testing.T, dataDir, id, workerAddress, token string, writable bool) {
	t.Helper()
	launches := filepath.Join(dataDir, "launches")
	if err := os.MkdirAll(launches, 0o700); err != nil {
		t.Fatal(err)
	}
	spec, err := json.Marshal(terminal.Spec{
		ID: id, Key: strings.Repeat("ab", 16), Agent: "codex",
		SessionID: testID, CWD: t.TempDir(), Home: t.TempDir(),
		Executable: "unused-for-the-proxy", Writable: writable,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launches, id+".json"), spec, 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint, err := json.Marshal(map[string]string{"address": workerAddress, "token": token})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launches, id+".endpoint"), endpoint, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readWSFrame(t *testing.T, conn *websocket.Conn) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	kind, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read browser terminal frame: %v", err)
	}
	return kind, data
}

// TestTerminalProxyProxiesWorkerAndEnforcesReadOnly is the service seam for
// ticket #9: the browser WebSocket is a proxy to the worker's loopback channel,
// output is relayed, and browser input never crosses the service while the
// launch is read-only.
func TestTerminalProxyProxiesWorkerAndEnforcesReadOnly(t *testing.T) {
	dataDir := t.TempDir()
	manager, err := terminal.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	received := make(chan string, 16)
	worker := fakeWorkerTerminal(t, "secret-token", received)
	defer worker.Close()

	id := strings.Repeat("c1", 16)
	workerAddress := strings.TrimPrefix(worker.URL, "http://")
	writeLaunchRegistry(t, dataDir, id, workerAddress, "secret-token", false)

	var assets fs.FS = fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>AgentRepo</title>")},
	}
	app := &Server{Terminal: manager, Assets: assets, AllowedHosts: map[string]bool{}}
	appServer := httptest.NewServer(app.Handler())
	defer appServer.Close()
	parsed, err := url.Parse(appServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	app.AllowedHosts = Hosts(port)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	browser, _, err := websocket.Dial(ctx, "ws://"+parsed.Host+"/api/launches/"+id+"/terminal", nil)
	if err != nil {
		t.Fatalf("dial service terminal: %v", err)
	}
	defer browser.CloseNow()
	browser.SetReadLimit(2 << 20)

	// The worker's handshake control frame and live output are relayed unchanged.
	kind, data := readWSFrame(t, browser)
	if kind != websocket.MessageText || !strings.Contains(string(data), `"writable":false`) {
		t.Fatalf("first proxied frame = %s", data)
	}
	kind, data = readWSFrame(t, browser)
	if kind != websocket.MessageBinary || string(data) != "FAKE-OUTPUT" {
		t.Fatalf("proxied output = %q", data)
	}

	// Read-only is enforced by the service, not only the UI: binary and JSON
	// input frames are dropped before they reach the worker.
	if err := browser.Write(ctx, websocket.MessageBinary, []byte("browser-proof\r")); err != nil {
		t.Fatal(err)
	}
	if err := browser.Write(ctx, websocket.MessageText, []byte(`{"type":"input","data":"YnJvd3Nlci1wcm9vZg=="}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		t.Fatalf("read-only input reached the worker: %q", frame)
	case <-time.After(400 * time.Millisecond):
	}

	// A mode request is a request, not a service-local decision: the service
	// forwards it so the worker can enable input (#10), and the worker's mode
	// frame is what actually opens the gate.
	modeRequest := `{"type":"mode","writable":true}`
	if err := browser.Write(ctx, websocket.MessageText, []byte(modeRequest)); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		if frame != modeRequest {
			t.Fatalf("worker received %q, want the mode request", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mode request was not forwarded to the worker")
	}

	// Size is a designed control frame (#10 enforces it); the service forwards
	// it so the worker can apply it later.
	sizeFrame := `{"type":"size","cols":80,"rows":24}`
	if err := browser.Write(ctx, websocket.MessageText, []byte(sizeFrame)); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		if frame != sizeFrame {
			t.Fatalf("worker received %q, want the size control", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("size control was not forwarded to the worker")
	}
}

// TestTerminalProxyRejectsUnknownLaunch keeps every non-ready launch behind a
// readable JSON 409 before any WebSocket upgrade happens.
func TestTerminalProxyRejectsUnknownLaunch(t *testing.T) {
	manager, err := terminal.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	app := &Server{Terminal: manager, AllowedHosts: map[string]bool{}}
	appServer := httptest.NewServer(app.Handler())
	defer appServer.Close()
	parsed, err := url.Parse(appServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	app.AllowedHosts = Hosts(port)

	response, err := http.Get(appServer.URL + "/api/launches/" + strings.Repeat("f", 32) + "/terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("unknown launch status = %d", response.StatusCode)
	}
	if response.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("unknown launch content type = %q", response.Header.Get("Content-Type"))
	}
	var failure map[string]string
	if err := json.NewDecoder(response.Body).Decode(&failure); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(failure["error"], "终端") {
		t.Fatalf("unknown launch error = %q", failure["error"])
	}
}
