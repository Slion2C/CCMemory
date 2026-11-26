package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"

	"github.com/coder/websocket"
)

// The Hub used to run every browser keystroke inside the SQLite writer
// transaction (Executions.Control) and write the frame to the Runner from
// inside that callback. A Runner with a stalled or half-open websocket then
// held the global write lock for up to WriteTimeout (5s), so every other
// Runner heartbeat and lease renewal failed with SQLITE_BUSY. The key path now
// validates read-only and writes to the Runner outside SQLite; this test blocks
// the Hub-to-Runner write and proves unrelated SQLite writes still complete.
func TestRemoteKeyWritesDoNotBlockOtherSQLiteWrites(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_writelock01", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)

	r := sessions.RunView{ID: "writelock-run", DeviceID: "dev_writelock01", RuntimeID: "rt-dev_writelock01", NativeKey: "claude:writelock"}
	e, err := srv.Executions.Apply(context.Background(), "writelock", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	base := "ws" + strings.TrimPrefix(server.URL, "http")
	dial := func(path string, header http.Header) (*websocket.Conn, error) {
		conn, _, err := websocket.Dial(context.Background(), base+path, &websocket.DialOptions{HTTPHeader: header})
		return conn, err
	}
	up, err := dial("/api/hub/executions/writelock/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	// The ready frame is sent before the relay is published, so a viewer may see
	// a short "not connected yet" answer while the handshake finishes; retry the
	// browser attach instead of failing the test on that known window.
	readRelayFrame(t, up, 3*time.Second)
	var browser *websocket.Conn
	for attempt := 0; attempt < 100 && browser == nil; attempt++ {
		conn, dialErr := dial("/api/hub/executions/writelock/terminal", headerCookie(admin))
		if dialErr != nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		browser = conn
	}
	if browser == nil {
		t.Fatal("browser terminal never attached")
	}
	defer browser.CloseNow()
	readBrowserFrame(t, browser) // mode
	readBrowserFrame(t, browser) // size
	readBrowserFrame(t, browser) // replay
	if err = browser.Write(context.Background(), websocket.MessageText, []byte(`{"type":"mode","writable":true}`)); err != nil {
		t.Fatal(err)
	}
	_, mode := readBrowserFrame(t, browser)
	if !wire.ModeAllowsWriting(mode) {
		t.Fatalf("input lease not granted: %s", mode)
	}

	// Nobody reads the Runner side of the relay, so the Hub fills the TCP window
	// and blocks on the key write. Flood with far more bytes than any loopback
	// socket buffer can absorb.
	frame := bytes.Repeat([]byte{'k'}, 32<<10)
	floodDone := make(chan struct{})
	floodErr := make(chan error, 1)
	go func() {
		defer close(floodDone)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for i := 0; i < 1024; i++ {
			if err := browser.Write(ctx, websocket.MessageBinary, frame); err != nil {
				floodErr <- err
				return
			}
		}
	}()
	// Let the Hub reach the blocked write before probing. If the flood finished
	// (or failed) within this window, no backpressure was established and the
	// probe would pass trivially; fail instead of reporting a false green.
	time.Sleep(100 * time.Millisecond)
	select {
	case <-floodDone:
		select {
		case err := <-floodErr:
			t.Fatalf("relay write path ended before backpressure was established: %v", err)
		default:
			t.Fatal("loopback buffered the entire flood; could not establish backpressure")
		}
	default:
	}
	for i := 0; i < 8; i++ {
		started := time.Now()
		if _, err := srv.Executions.Apply(context.Background(), fmt.Sprintf("writelock-probe-%d", i), sessions.ExecutionRequest{Action: "unknown"}); err != nil {
			t.Fatalf("SQLite write while the Runner relay write was blocked: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("unrelated SQLite write took %s while the relay write was blocked", elapsed)
		}
	}
	_ = browser.CloseNow()
	select {
	case <-floodDone:
	case <-time.After(2 * time.Second):
	}
}
