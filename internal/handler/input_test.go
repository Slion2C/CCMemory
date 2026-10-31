package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/service/terminal"
)

// TestTerminalProxyFollowsWorkerWritability is the service seam for ticket #10:
// the service starts closed, learns the authoritative mode from the worker's
// frames, forwards input only while the worker says this browser may write, and
// stops forwarding the instant a read-only mode request is sent.
func TestTerminalProxyFollowsWorkerWritability(t *testing.T) {
	dataDir := t.TempDir()
	manager, err := terminal.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	received := make(chan string, 64)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mode-token" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := context.Background()
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageBinary {
				received <- "BINARY:" + string(data)
				continue
			}
			received <- "TEXT:" + string(data)
			var message struct {
				Type     string `json:"type"`
				Writable bool   `json:"writable"`
			}
			if json.Unmarshal(data, &message) != nil {
				continue
			}
			switch message.Type {
			case "mode":
				// The fake worker is authoritative and answers a mode request
				// with the resulting global mode and the requesting browser's
				// writer lease.
				reply := fmt.Sprintf(`{"type":"mode","writable":%t,"writer":%t}`,
					message.Writable, message.Writable)
				_ = conn.Write(ctx, websocket.MessageText, []byte(reply))
			case "size":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"size","cols":80,"rows":24}`))
			}
		}
	}))
	defer worker.Close()

	id := strings.Repeat("d1", 16)
	writeLaunchRegistry(t, dataDir, id, strings.TrimPrefix(worker.URL, "http://"), "mode-token", false)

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

	// 1. Before any authoritative mode frame, browser bytes never cross the
	// service, even though the launch record itself is not the gate.
	if err := browser.Write(ctx, websocket.MessageBinary, []byte("before-mode\r")); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		t.Fatalf("input crossed the service before a mode frame: %q", frame)
	case <-time.After(400 * time.Millisecond):
	}

	// 2. The enable request is forwarded; the worker answers and the service
	// opens the gate only for its authoritative writable/writer reply.
	if err := browser.Write(ctx, websocket.MessageText, []byte(`{"type":"mode","writable":true}`)); err != nil {
		t.Fatal(err)
	}
	kind, data := readWSFrame(t, browser)
	if kind != websocket.MessageText || !strings.Contains(string(data), `"writable":true`) ||
		!strings.Contains(string(data), `"writer":true`) {
		t.Fatalf("enable reply = %s", data)
	}
	select {
	case frame := <-received:
		if !strings.Contains(frame, `"type":"mode"`) {
			t.Fatalf("worker received %q, want the mode request", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mode request was not forwarded to the worker")
	}

	if err := browser.Write(ctx, websocket.MessageBinary, []byte("allowed\r")); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		if frame != "BINARY:allowed\r" {
			t.Fatalf("worker received %q, want the enabled input", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("enabled input was not forwarded to the worker")
	}

	// 3. Switching back to read-only stops forwarding immediately: the bytes
	// sent right after the mode request never reach the worker.
	if err := browser.Write(ctx, websocket.MessageText, []byte(`{"type":"mode","writable":false}`)); err != nil {
		t.Fatal(err)
	}
	if err := browser.Write(ctx, websocket.MessageBinary, []byte("after-off\r")); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		if !strings.Contains(frame, `"type":"mode"`) || !strings.Contains(frame, `"writable":false`) {
			t.Fatalf("worker received %q, want only the read-only mode request", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read-only mode request was not forwarded")
	}

	// 4. Size frames are viewport controls, not input: they always cross.
	sizeFrame := `{"type":"size","cols":70,"rows":20}`
	if err := browser.Write(ctx, websocket.MessageText, []byte(sizeFrame)); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		if frame != "TEXT:"+sizeFrame {
			t.Fatalf("worker received %q, want the size control", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("size control was not forwarded to the worker")
	}
}
