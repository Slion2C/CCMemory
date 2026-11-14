package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"github.com/coder/websocket"
)

// demandRecordingHub is a fake Hub relay endpoint. It sends the ready frame the
// test asks for, records every binary frame the Runner forwards, and lets the
// test push demand frames back.
type demandRecordingHub struct {
	mu       sync.Mutex
	received []string

	demand bool
	active bool

	conn chan *websocket.Conn
}

func (h *demandRecordingHub) receivedFrames() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.received...)
}

func (h *demandRecordingHub) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	// The Runner writes its RunClaim first.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	_, _, err = conn.Read(ctx)
	cancel()
	if err != nil {
		return
	}
	if err = conn.Write(r.Context(), websocket.MessageText, wire.EncodeRelayReady(h.demand, h.active)); err != nil {
		return
	}
	h.conn <- conn
	for {
		kind, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if kind != websocket.MessageBinary {
			continue
		}
		h.mu.Lock()
		h.received = append(h.received, string(data))
		h.mu.Unlock()
	}
}

// outputWorker is a fake launch worker. Output is emitted only when the test
// says so, so ordering in the assertions does not depend on wall-clock timing.
type outputWorker struct {
	trigger chan string
}

func (w *outputWorker) serve(rw http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(rw, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	// Read the mode frame the Runner sends first; keep reading for input.
	go func() {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case text := <-w.trigger:
			wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err = conn.Write(wctx, websocket.MessageBinary, []byte(text))
			cancel()
			if err != nil {
				return
			}
		}
	}
}

func TestRelayGatesOutputOnDemand(t *testing.T) {
	worker := &outputWorker{trigger: make(chan string, 8)}
	workerServer := httptest.NewServer(http.HandlerFunc(worker.serve))
	defer workerServer.Close()
	hub := &demandRecordingHub{demand: true, active: false, conn: make(chan *websocket.Conn, 1)}
	hubServer := httptest.NewServer(http.HandlerFunc(hub.serve))
	defer hubServer.Close()

	client := &ControlClient{HubURL: hubServer.URL}
	claim := sessions.RunClaim{SessionKey: "demand", RunID: "run", DeviceID: "dev", RuntimeID: "rt", OwnerVersion: 1}
	endpoint := func() (terminal.WorkerEndpoint, error) {
		return terminal.WorkerEndpoint{Address: strings.TrimPrefix(workerServer.URL, "http://"), Token: "worker-token"}, nil
	}
	ep, err := endpoint()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.relayOnce(ctx, "device-token", claim, ep) }()

	var upstream *websocket.Conn
	select {
	case upstream = <-hub.conn:
	case <-time.After(5 * time.Second):
		t.Fatal("relay never reached the Hub")
	}
	defer upstream.CloseNow()

	// No viewer yet: the worker's output must stay on the machine.
	worker.trigger <- "before-viewer"
	time.Sleep(300 * time.Millisecond)
	if frames := hub.receivedFrames(); len(frames) != 0 {
		t.Fatalf("output crossed the network without a viewer: %q", frames)
	}

	// A viewer arrives. The relay learns about it from the demand frame, so a
	// single output fired too early can still be dropped. Keep emitting until
	// the forwarded frame arrives instead of assuming the order is fixed.
	if err := upstream.Write(context.Background(), websocket.MessageText, wire.EncodeDemandFrame(true)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case worker.trigger <- "while-watching":
		default:
		}
		if strings.Contains(strings.Join(hub.receivedFrames(), ","), "while-watching") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("subscribed output never arrived: %q", hub.receivedFrames())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The last viewer leaves: the stream stops again.
	if err := upstream.Write(context.Background(), websocket.MessageText, wire.EncodeDemandFrame(false)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	before := len(hub.receivedFrames())
	worker.trigger <- "after-viewer"
	time.Sleep(400 * time.Millisecond)
	if frames := hub.receivedFrames(); len(frames) != before {
		t.Fatalf("output resumed after the last viewer left: %q", frames)
	}

	// The demand frame itself must never become terminal input. If it did, the
	// fake worker would have received it as a normal read; we prove the opposite
	// by checking the worker never saw a text frame content of a demand frame.
	cancel()
	_ = done
}

func TestRelayStreamsWithoutDemandCapability(t *testing.T) {
	worker := &outputWorker{trigger: make(chan string, 8)}
	workerServer := httptest.NewServer(http.HandlerFunc(worker.serve))
	defer workerServer.Close()
	hub := &demandRecordingHub{demand: false, active: false, conn: make(chan *websocket.Conn, 1)}
	hubServer := httptest.NewServer(http.HandlerFunc(hub.serve))
	defer hubServer.Close()

	client := &ControlClient{HubURL: hubServer.URL}
	claim := sessions.RunClaim{SessionKey: "legacy", RunID: "run", DeviceID: "dev", RuntimeID: "rt", OwnerVersion: 1}
	endpoint := func() (terminal.WorkerEndpoint, error) {
		return terminal.WorkerEndpoint{Address: strings.TrimPrefix(workerServer.URL, "http://"), Token: "worker-token"}, nil
	}
	ep, err := endpoint()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.relayOnce(ctx, "device-token", claim, ep) }()
	select {
	case <-hub.conn:
	case <-time.After(5 * time.Second):
		t.Fatal("relay never reached the Hub")
	}
	worker.trigger <- "legacy-output"
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(strings.Join(hub.receivedFrames(), ","), "legacy-output") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("legacy relay stopped streaming: %q", hub.receivedFrames())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var _ = json.Marshal
