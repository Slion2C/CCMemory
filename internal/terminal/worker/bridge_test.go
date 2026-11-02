package worker

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	terminalwire "agentrepo/internal/protocol/terminal"
	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"

	"github.com/coder/websocket"
)

// dialWorker opens the worker's loopback terminal channel the same way the
// service does: WorkerEndpoint file + random bearer token.
func dialWorker(t *testing.T, specPath string) (*websocket.Conn, terminal.WorkerEndpoint) {
	t.Helper()
	ep := readEndpointFile(t, specPath)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+ep.Address+"/terminal", &websocket.DialOptions{
		HTTPHeader: map[string][]string{"Authorization": {"Bearer " + ep.Token}},
	})
	if err != nil {
		t.Fatalf("dial worker terminal: %v", err)
	}
	// Replay is up to 1 MiB in a single message, beyond the library default.
	conn.SetReadLimit(2 << 20)
	return conn, ep
}

func readEndpointFile(t *testing.T, specPath string) terminal.WorkerEndpoint {
	t.Helper()
	path := records.EndpointPathFor(specPath)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			var ep terminal.WorkerEndpoint
			if err := json.Unmarshal(data, &ep); err != nil {
				t.Fatalf("WorkerEndpoint file is not JSON: %v", err)
			}
			return ep
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("worker never wrote %s", path)
	return terminal.WorkerEndpoint{}
}

type terminalFrame struct {
	kind websocket.MessageType
	text string
	data []byte
}

func readFrame(t *testing.T, conn *websocket.Conn) terminalFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	kind, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read terminal frame: %v", err)
	}
	return terminalFrame{kind: kind, text: string(data), data: data}
}

// readUntilBinary returns the first binary frame accepted by match, skipping
// control frames. It keeps reading the replay/live stream in order.
func readBinary(t *testing.T, conn *websocket.Conn, contains string) terminalFrame {
	t.Helper()
	for i := 0; i < 100; i++ {
		frame := readFrame(t, conn)
		if frame.kind == websocket.MessageBinary && strings.Contains(string(frame.data), contains) {
			return frame
		}
	}
	t.Fatalf("terminal stream never contained %q", contains)
	return terminalFrame{}
}

func waitForCondition(t *testing.T, message string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(message)
}

// TestWorkerTerminalChannelReplayReadOnlyAndReconnect is the process seam for
// ticket #9: a browser client sees the same fake Agent PTY output as the native
// console, can never write while the launch is read-only, and a reconnect
// replays the recent output while the Agent keeps running.
func TestWorkerTerminalChannelReplayReadOnlyAndReconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("9a", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
		// Writable is intentionally false: ticket #9 is read-only by protocol.
	})

	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	inReader, inWriter := io.Pipe()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runWithIO(specPath, inReader, out) }()
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")

	ep := readEndpointFile(t, specPath)

	// The channel is authenticated by a random bearer token and rejects
	// browser-style origins, so the page can only reach the worker via service.
	for name, dial := range map[string]func() error{
		"missing token": func() error {
			conn, _, err := websocket.Dial(context.Background(), "ws://"+ep.Address+"/terminal", nil)
			if conn != nil {
				_ = conn.CloseNow()
			}
			return err
		},
		"wrong token": func() error {
			conn, _, err := websocket.Dial(context.Background(), "ws://"+ep.Address+"/terminal", &websocket.DialOptions{
				HTTPHeader: map[string][]string{"Authorization": {"Bearer wrong"}},
			})
			if conn != nil {
				_ = conn.CloseNow()
			}
			return err
		},
	} {
		if err := dial(); err == nil {
			t.Fatalf("%s was accepted by the worker terminal channel", name)
		}
	}

	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()

	// 1. mode: the worker states the protocol-level read-only default.
	mode := readFrame(t, conn)
	var modeMessage struct {
		Type     string `json:"type"`
		Writable bool   `json:"writable"`
	}
	if mode.kind != websocket.MessageText || json.Unmarshal([]byte(mode.text), &modeMessage) != nil {
		t.Fatalf("first frame is not a mode control: %+v", mode)
	}
	if modeMessage.Type != "mode" || modeMessage.Writable {
		t.Fatalf("terminal did not report read-only mode: %s", mode.text)
	}

	// 2. size: the shared PTY's current size (resize enforcement is #10).
	size := readFrame(t, conn)
	if size.kind != websocket.MessageText || !strings.Contains(size.text, `"type":"size"`) {
		t.Fatalf("second frame is not a size control: %+v", size)
	}

	// 3. replay marker + raw replay bytes. The marker must say this is not a
	// full screen snapshot.
	marker := readFrame(t, conn)
	var replay struct {
		Type   string `json:"type"`
		Limit  int    `json:"limit"`
		Bytes  int    `json:"bytes"`
		Notice string `json:"notice"`
	}
	if marker.kind != websocket.MessageText || json.Unmarshal([]byte(marker.text), &replay) != nil {
		t.Fatalf("third frame is not a replay marker: %+v", marker)
	}
	if replay.Type != "replay" || replay.Limit != terminalwire.ReplayLimit {
		t.Fatalf("replay marker = %s", marker.text)
	}
	if !strings.Contains(replay.Notice, "1 MiB") || !strings.Contains(replay.Notice, "不是完整屏幕快照") {
		t.Fatalf("replay notice is not the documented caveat: %q", replay.Notice)
	}
	firstReplay := readFrame(t, conn)
	if firstReplay.kind != websocket.MessageBinary || len(firstReplay.data) != replay.Bytes {
		t.Fatalf("replay bytes = %d, marker = %d", len(firstReplay.data), replay.Bytes)
	}
	if !strings.Contains(string(firstReplay.data), "FAKE-READY") {
		t.Fatalf("replay lacks the Agent's earlier output: %q", string(firstReplay.data))
	}

	// Native console input reaches the shared PTY and both streams see it.
	if _, err := inWriter.Write([]byte("hello\r")); err != nil {
		t.Fatal(err)
	}
	readBinary(t, conn, "ECHO:hello")

	// Browser input is dropped at the protocol level while read-only. Both the
	// binary and the JSON input frame are ignored.
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("browser-proof\r")); err != nil {
		t.Fatal(err)
	}
	encoded := `{"type":"input","data":"YnJvd3Nlci1wcm9vZg=="}`
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(encoded)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if strings.Contains(out.String(), "ECHO:browser-proof") || strings.Contains(out.String(), "browser-proof") {
		t.Fatalf("read-only launch accepted browser input: %q", out.String())
	}

	// Closing the browser connection must not stop the native Agent.
	if err := conn.Close(websocket.StatusNormalClosure, "page closed"); err != nil {
		t.Logf("close: %v", err)
	}
	if _, err := inWriter.Write([]byte("after-close\r")); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, out, "ECHO:after-close")
	if state := waitForStatus(t, specPath, terminal.StatusRunning); state.Status != terminal.StatusRunning {
		t.Fatalf("worker left running after the browser closed: %+v", state)
	}

	// Reconnecting replays the recent output (including bytes produced while no
	// browser was attached).
	second, _ := dialWorker(t, specPath)
	defer second.CloseNow()
	_ = readFrame(t, second) // mode
	_ = readFrame(t, second) // size
	secondMarker := readFrame(t, second)
	if !strings.Contains(secondMarker.text, `"type":"replay"`) {
		t.Fatalf("reconnect first control is not replay: %s", secondMarker.text)
	}
	secondReplay := readFrame(t, second)
	if secondReplay.kind != websocket.MessageBinary {
		t.Fatalf("reconnect replay is not binary: %+v", secondReplay)
	}
	for _, want := range []string{"ECHO:hello", "ECHO:after-close"} {
		if !strings.Contains(string(secondReplay.data), want) {
			t.Fatalf("reconnect replay lacks %q: %q", want, string(secondReplay.data))
		}
	}

	if _, err := inWriter.Write([]byte("quit\r")); err != nil {
		t.Fatal(err)
	}
	_ = inWriter.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker exited with error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not exit")
	}
	waitForStatus(t, specPath, terminal.StatusExited)
}

// TestWorkerReplayIsBoundedToRecentBytes proves the rolling buffer keeps only
// the most recent 1 MiB and the marker describes the replay honestly.
func TestWorkerReplayIsBoundedToRecentBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("9b", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "flood-small")
	inReader, inWriter := io.Pipe()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runWithIO(specPath, inReader, out) }()
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FLOOD-END")

	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()
	_ = readFrame(t, conn) // mode
	_ = readFrame(t, conn) // size
	marker := readFrame(t, conn)
	var replay struct {
		Bytes   int   `json:"bytes"`
		Dropped int64 `json:"dropped"`
	}
	_ = json.Unmarshal([]byte(marker.text), &replay)
	if replay.Bytes > terminalwire.ReplayLimit {
		t.Fatalf("replay holds %d bytes, limit is %d", replay.Bytes, terminalwire.ReplayLimit)
	}
	if replay.Dropped <= 0 {
		t.Fatalf("marker did not report dropped bytes: %s", marker.text)
	}
	replayFrame := readFrame(t, conn)
	if len(replayFrame.data) != replay.Bytes {
		t.Fatalf("replay bytes = %d, marker = %d", len(replayFrame.data), replay.Bytes)
	}
	if strings.Contains(string(replayFrame.data), "REPLAY-START") {
		t.Fatal("replay still contains output older than the 1 MiB window")
	}
	if !strings.Contains(string(replayFrame.data), "FLOOD-END") {
		t.Fatal("replay does not contain the most recent output")
	}

	if _, err := inWriter.Write([]byte("quit\r")); err != nil {
		t.Fatal(err)
	}
	_ = inWriter.Close()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not exit")
	}
}

// TestWorkerDisconnectsSlowClientWithoutBlockingAgent proves the bounded
// per-browser queue: a client that never reads is dropped while the Agent keeps
// producing output and stays running.
func TestWorkerDisconnectsSlowClientWithoutBlockingAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("9c", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	inReader, inWriter := io.Pipe()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runWithIO(specPath, inReader, out) }()
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")

	// This client performs the handshake and then never reads. The Agent floods
	// well beyond the replay window and the per-client queue.
	slow, _ := dialWorker(t, specPath)
	defer slow.CloseNow()

	if _, err := inWriter.Write([]byte("flood\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)

	// The reconnect capacity proves the agent is not blocked by the slow client
	// while it is still producing output.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	disconnected := false
	for !disconnected {
		if _, _, err := slow.Read(ctx); err != nil {
			disconnected = true
		}
	}
	if !disconnected {
		t.Fatal("slow client was never disconnected")
	}

	waitForStatus(t, specPath, terminal.StatusRunning)
	if _, err := inWriter.Write([]byte("after-flood\r")); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, out, "ECHO:after-flood")

	if _, err := inWriter.Write([]byte("quit\r")); err != nil {
		t.Fatal(err)
	}
	_ = inWriter.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("worker did not exit")
	}
}
