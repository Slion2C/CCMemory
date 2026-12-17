package worker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	terminalwire "agentrepo/internal/protocol/terminal"
	terminal "agentrepo/internal/terminal"

	"github.com/coder/websocket"
)

// modeMessage is the worker-authoritative writability control. Writer is a
// pointer so tests can require the field instead of accepting a missing one as
// false.
type modeMessage struct {
	Type     string `json:"type"`
	Writable bool   `json:"writable"`
	Writer   *bool  `json:"writer"`
	Reason   string `json:"reason"`
}

func readModeControl(t *testing.T, conn *websocket.Conn) modeMessage {
	t.Helper()
	for i := 0; i < 300; i++ {
		f := readFrame(t, conn)
		if f.kind != websocket.MessageText {
			continue
		}
		var message modeMessage
		if json.Unmarshal([]byte(f.text), &message) != nil || message.Type != "mode" {
			continue
		}
		return message
	}
	t.Fatal("terminal stream never delivered a mode control")
	return modeMessage{}
}

func readSizeControl(t *testing.T, conn *websocket.Conn) (int, int) {
	t.Helper()
	for i := 0; i < 300; i++ {
		f := readFrame(t, conn)
		if f.kind != websocket.MessageText {
			continue
		}
		var message struct {
			Type string `json:"type"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
		}
		if json.Unmarshal([]byte(f.text), &message) != nil || message.Type != "size" {
			continue
		}
		return message.Cols, message.Rows
	}
	t.Fatal("terminal stream never delivered a size control")
	return 0, 0
}

// drainHandshake consumes mode, size and the replay marker (plus replay bytes)
// that every browser connection receives first.
func drainHandshake(t *testing.T, conn *websocket.Conn, writable bool) modeMessage {
	t.Helper()
	mode := readModeControl(t, conn)
	if mode.Type != "mode" || mode.Writable != writable {
		t.Fatalf("handshake mode = %+v, want writable %v", mode, writable)
	}
	readSizeControl(t, conn)
	marker := readFrame(t, conn)
	var replay struct {
		Type  string `json:"type"`
		Bytes int    `json:"bytes"`
	}
	if marker.kind != websocket.MessageText || json.Unmarshal([]byte(marker.text), &replay) != nil ||
		replay.Type != "replay" {
		t.Fatalf("third handshake frame is not a replay marker: %+v", marker)
	}
	if replay.Bytes > 0 {
		replayed := readFrame(t, conn)
		if replayed.kind != websocket.MessageBinary || len(replayed.data) != replay.Bytes {
			t.Fatalf("replay bytes = %d, marker = %d", len(replayed.data), replay.Bytes)
		}
	}
	return mode
}

func sendMode(t *testing.T, conn *websocket.Conn, writable bool) {
	t.Helper()
	payload := fmt.Sprintf(`{"type":"mode","writable":%t}`, writable)
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(payload)); err != nil {
		t.Fatalf("send mode %v: %v", writable, err)
	}
}

func sendPreemptMode(t *testing.T, conn *websocket.Conn, writable bool) {
	t.Helper()
	payload := fmt.Sprintf(`{"type":"mode","writable":%t,"preempt":true}`, writable)
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(payload)); err != nil {
		t.Fatalf("send preempt mode %v: %v", writable, err)
	}
}

func sendBinary(t *testing.T, conn *websocket.Conn, data string) {
	t.Helper()
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte(data)); err != nil {
		t.Fatalf("send input %q: %v", data, err)
	}
}

func sendJSONInput(t *testing.T, conn *websocket.Conn, data string) {
	t.Helper()
	payload := fmt.Sprintf(`{"type":"input","data":%q}`, base64.StdEncoding.EncodeToString([]byte(data)))
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(payload)); err != nil {
		t.Fatalf("send JSON input: %v", err)
	}
}

// startWorkerForTest runs the worker in a goroutine. The stop path is registered
// before the goroutine starts, so a failed assertion still asks the worker to
// quit, waits for it to return, and releases the session lock before TempDir
// cleanup runs (Cleanup is last-in-first-out, and TempDir is registered earlier).
func startWorkerForTest(t *testing.T, specPath string) (*io.PipeWriter, *lockedBuffer, <-chan error) {
	t.Helper()
	h := startWorkerHandle(t, specPath)
	return h.in, h.out, h.done
}

// workerHandle exposes one in-package worker run. Its cleanup is registered
// before the goroutine starts, so every test exit path cancels and joins it.
type workerHandle struct {
	in     *io.PipeWriter
	out    *lockedBuffer
	done   <-chan error
	cancel context.CancelFunc
	exited <-chan struct{}
}

func startWorkerHandle(t *testing.T, specPath string) *workerHandle {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	inReader, inWriter := io.Pipe()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	exited := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		stopWorkerForTest(t, inWriter, exited)
	})
	go func() {
		defer close(exited)
		done <- runWithIOContext(ctx, specPath, inReader, out)
	}()
	return &workerHandle{in: inWriter, out: out, done: done, cancel: cancel, exited: exited}
}

// stopWorkerForTest runs in Cleanup, so it executes after success and after any
// Fatal. The caller has already cancelled the worker context, which kills the
// Agent child and closes the PTY. This waits for runWithIOContext to return,
// which releases the session lock and removes the endpoint file, then closes
// the input pipe. It is idempotent: a worker that already exited returns at once.
func stopWorkerForTest(t *testing.T, inWriter *io.PipeWriter, exited <-chan struct{}) {
	t.Helper()
	defer func() { _ = inWriter.Close() }()
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Error("worker did not return after cancellation; its goroutine, PTY and session lock may still be held")
	}
}

// readBinaryUntil reads binary frames in stream order until the joined payload
// contains want. Frame boundaries can fall inside want, so matching runs on the
// accumulated bytes instead of frame by frame.
func readBinaryUntil(t *testing.T, conn *websocket.Conn, want string) {
	t.Helper()
	var acc strings.Builder
	for i := 0; i < 200; i++ {
		frame := readFrame(t, conn)
		if frame.kind != websocket.MessageBinary {
			continue
		}
		acc.Write(frame.data)
		if strings.Contains(acc.String(), want) {
			return
		}
	}
	t.Fatalf("terminal stream never contained %q", want)
}

func quitWorker(t *testing.T, inWriter *io.PipeWriter, done <-chan error) {
	t.Helper()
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
}

// TestWorkerExplicitInputGatingAndByteFidelity is the ticket #10 process seam:
// browser input is dropped until an explicit mode frame enables it, is passed
// through byte-for-byte afterwards (raw binary, JSON base64 and chunked paste),
// and switching back to read-only stops it immediately.
func TestWorkerExplicitInputGatingAndByteFidelity(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("a1", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
		// Explicitly read-only at launch: enabling input is the browser's step.
		Writable: false,
	})

	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	inWriter, out, done := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")

	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()
	drainHandshake(t, conn, false)

	// 1. Read-only at the protocol level: raw and JSON input never reach the PTY.
	sendBinary(t, conn, "blocked\r")
	sendJSONInput(t, conn, "also-blocked\r")
	time.Sleep(500 * time.Millisecond)
	if strings.Contains(out.String(), "ECHO:blocked") || strings.Contains(out.String(), "ECHO:also-blocked") {
		t.Fatalf("read-only worker accepted browser input: %q", out.String())
	}

	// 2. The explicit enable mode frame makes this client the single writer.
	sendMode(t, conn, true)
	enabled := readModeControl(t, conn)
	if !enabled.Writable || enabled.Writer == nil || !*enabled.Writer {
		t.Fatalf("enable mode = %+v, want writable writer", enabled)
	}

	// 3. Keyboard bytes arrive unchanged, including multi-byte UTF-8.
	sendBinary(t, conn, "hello世界\r")
	readBinary(t, conn, "ECHO:hello世界")

	// 4. The JSON base64 input frame is the same byte path.
	sendJSONInput(t, conn, "json-path\r")
	readBinary(t, conn, "ECHO:json-path")

	// 5. A paste is delivered as consecutive binary frames (the browser chunks
	// at 16 KiB); the worker must concatenate them in order without loss.
	// The assertion is on the bytes the fake Agent actually read: its RECV line
	// carries the exact length and SHA-256 of the line. The echoed payload is not
	// compared, because ConPTY soft-wraps it at the console width with CRLF and
	// erase sequences, so a literal substring match cannot succeed.
	var pasted strings.Builder
	for i := 0; i < 40; i++ {
		part := fmt.Sprintf("paste-%02d-", i)
		pasted.WriteString(part)
		sendBinary(t, conn, part)
	}
	sendBinary(t, conn, "\r")
	sum := sha256.Sum256([]byte(pasted.String()))
	readBinaryUntil(t, conn, fmt.Sprintf("RECV:%d %s", pasted.Len(), hex.EncodeToString(sum[:])))

	// 6. Switching back to read-only stops input immediately.
	sendMode(t, conn, false)
	disabled := readModeControl(t, conn)
	if disabled.Writable {
		t.Fatalf("disable mode = %+v, want read-only", disabled)
	}
	sendBinary(t, conn, "after-off\r")
	time.Sleep(500 * time.Millisecond)
	if strings.Contains(out.String(), "ECHO:after-off") {
		t.Fatalf("worker accepted input after read-only was restored: %q", out.String())
	}

	quitWorker(t, inWriter, done)
	waitForStatus(t, specPath, terminal.StatusExited)
}

// TestWorkerCtrlCReachesAgentAsInterrupt proves the Ctrl+C button path: 0x03 is
// sent as ordinary PTY input and the Agent reacts with its interrupt handling.
func TestWorkerCtrlCReachesAgentAsInterrupt(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("a2", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "ctrl-c")
	inReader, inWriter := io.Pipe()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runWithIO(specPath, inReader, out) }()
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")

	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()
	drainHandshake(t, conn, false)
	sendMode(t, conn, true)
	if mode := readModeControl(t, conn); !mode.Writable {
		t.Fatalf("could not enable input: %+v", mode)
	}

	// 0x03 is exactly what a terminal sends for Ctrl+C.
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte{0x03}); err != nil {
		t.Fatal(err)
	}
	// The fake Agent's interrupt handler proves the event reached the process:
	// it prints the marker and then exits, which the worker reports as exited.
	waitForOutput(t, out, "FAKE-SIGINT")
	_ = inWriter.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker should report the Agent's clean interrupt exit: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not exit after the fake Agent handled Ctrl+C")
	}
	waitForStatus(t, specPath, terminal.StatusExited)
}

// A TUI owns Ctrl+C as input, not necessarily an OS signal. Keep this separate
// from the cooked-console signal test so neither contract can mask the other.
func TestWorkerCtrlCReachesRawAgentAsByte(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	t.Setenv("AGENTREPO_FAKE_AGENT", "ctrl-c-raw")
	specPath := writeLaunchSpec(t, t.TempDir(), terminal.Spec{
		Key: strings.Repeat("a4", 16), Agent: "codex", SessionID: testSessionID,
		CWD: t.TempDir(), Home: t.TempDir(), Executable: selfExecutable(t),
		Args: []string{"-test.run=^TestFakeAgentProcess$"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in, input := io.Pipe()
	defer input.Close()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runWithIOContext(ctx, specPath, in, out) }()
	waitForOutput(t, out, "FAKE-READY")
	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()
	drainHandshake(t, conn, false)
	sendMode(t, conn, true)
	if mode := readModeControl(t, conn); !mode.Writable {
		t.Fatalf("could not enable input: %+v", mode)
	}
	sendBinary(t, conn, "\x03")
	waitForOutput(t, out, "FAKE-RAW-INTERRUPT:03")
	sendBinary(t, conn, "after-interrupt-中文\rsecond-line\r")
	waitForOutput(t, out, "ECHO:after-interrupt-中文")
	waitForOutput(t, out, "ECHO:second-line")
	quitWorker(t, input, done)
	waitForStatus(t, specPath, terminal.StatusExited)
}

// TestWorkerAppliesBrowserResizeToPTY proves a size frame changes the shared
// PTY, not just the browser view: the fake Agent reports the console size it
// actually sees and the worker broadcasts the applied size to browsers.
func TestWorkerAppliesBrowserResizeToPTY(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("a3", 16),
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

	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()
	drainHandshake(t, conn, false)

	// Size is viewport state, not writability state: a read-only viewer can
	// still request an explicit size.
	request := `{"type":"size","cols":88,"rows":24}`
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(request)); err != nil {
		t.Fatal(err)
	}
	cols, rows := readSizeControl(t, conn)
	if cols != 88 || rows != 24 {
		t.Fatalf("broadcast size = %dx%d, want 88x24", cols, rows)
	}

	// The PTY itself was resized: ask the fake Agent for its console size.
	sendMode(t, conn, true)
	if mode := readModeControl(t, conn); !mode.Writable {
		t.Fatalf("could not enable input: %+v", mode)
	}
	sendBinary(t, conn, "size\r")
	readBinary(t, conn, "SIZE:88 24")

	// Out-of-range requests are clamped, never silently dropped.
	clamped := `{"type":"size","cols":1000,"rows":500}`
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(clamped)); err != nil {
		t.Fatal(err)
	}
	cols, rows = readSizeControl(t, conn)
	if cols != terminalwire.MaxCols || rows != terminalwire.MaxRows {
		t.Fatalf("clamped size = %dx%d, want %dx%d", cols, rows, terminalwire.MaxCols, terminalwire.MaxRows)
	}

	quitWorker(t, inWriter, done)
	waitForStatus(t, specPath, terminal.StatusExited)
}

// TestWorkerSerializesBrowserInputToOneWriter proves the single-writer rule:
// when two browsers are both in web-input mode, only the lease holder's bytes
// reach the shared PTY, the other window is told who is typing, and the lease
// moves when the writer disconnects.
func TestWorkerSerializesBrowserInputToOneWriter(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("a4", 16),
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

	first, _ := dialWorker(t, specPath)
	drainHandshake(t, first, false)
	sendMode(t, first, true)
	if mode := readModeControl(t, first); mode.Writer == nil || !*mode.Writer {
		t.Fatalf("first browser did not receive the writer lease: %+v", mode)
	}

	second, _ := dialWorker(t, specPath)
	defer second.CloseNow()
	observed := drainHandshake(t, second, true)
	if observed.Writer == nil || *observed.Writer {
		t.Fatalf("second browser claimed the writer lease: %+v", observed)
	}
	if !strings.Contains(observed.Reason, "另一个窗口正在输入") {
		t.Fatalf("second browser is not told who is typing: %q", observed.Reason)
	}

	// The non-writer's input is dropped; the writer's input is not.
	sendBinary(t, second, "from-second\r")
	time.Sleep(500 * time.Millisecond)
	if strings.Contains(out.String(), "ECHO:from-second") {
		t.Fatal("non-writer browser input reached the shared PTY")
	}
	sendBinary(t, first, "from-first\r")
	waitForOutput(t, out, "ECHO:from-first")

	// Closing the writer hands the lease to the remaining browser.
	if err := first.Close(websocket.StatusNormalClosure, "page closed"); err != nil {
		t.Logf("close first: %v", err)
	}
	promoted := readModeControl(t, second)
	if promoted.Writer == nil || !*promoted.Writer {
		t.Fatalf("remaining browser was not promoted: %+v", promoted)
	}
	sendBinary(t, second, "from-second\r")
	waitForOutput(t, out, "ECHO:from-second")

	quitWorker(t, inWriter, done)
	waitForStatus(t, specPath, terminal.StatusExited)
}

// TestWorkerPreemptTakesTheWriterLease proves the operator-confirmed takeover:
// a normal acquire cannot steal the single-writer lease, while an explicit
// preempt moves it to the requesting browser and tells the old writer it lost
// input. The Hub terminal uses this for the read-only "抢占输入" affordance.
func TestWorkerPreemptTakesTheWriterLease(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("a5", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	inWriter, out, done := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")

	first, _ := dialWorker(t, specPath)
	defer first.CloseNow()
	drainHandshake(t, first, false)
	sendMode(t, first, true)
	if mode := readModeControl(t, first); mode.Writer == nil || !*mode.Writer {
		t.Fatalf("first browser did not receive the writer lease: %+v", mode)
	}

	second, _ := dialWorker(t, specPath)
	defer second.CloseNow()
	observed := drainHandshake(t, second, true)
	if observed.Writer == nil || *observed.Writer {
		t.Fatalf("second browser claimed the writer lease: %+v", observed)
	}

	// A plain acquire flips the launch-wide mode but must not steal the lease.
	sendMode(t, second, true)
	if mode := readModeControl(t, second); mode.Writer == nil || *mode.Writer {
		t.Fatalf("plain acquire stole the writer lease: %+v", mode)
	}
	_ = readModeControl(t, first) // drain the broadcast that kept first as writer

	sendPreemptMode(t, second, true)
	if mode := readModeControl(t, second); mode.Writer == nil || !*mode.Writer {
		t.Fatalf("preempt did not move the writer lease: %+v", mode)
	}
	if mode := readModeControl(t, first); mode.Writer == nil || *mode.Writer {
		t.Fatalf("old writer kept the lease after preempt: %+v", mode)
	}

	// The new writer can type; the displaced browser is now read-only.
	sendBinary(t, second, "preempt-second\r")
	waitForOutput(t, out, "ECHO:preempt-second")
	sendBinary(t, first, "preempt-first\r")
	time.Sleep(500 * time.Millisecond)
	if strings.Contains(out.String(), "ECHO:preempt-first") {
		t.Fatal("displaced browser still reached the shared PTY")
	}

	quitWorker(t, inWriter, done)
	waitForStatus(t, specPath, terminal.StatusExited)
}

// TestClampBrowserSize keeps the documented size bounds honest: out-of-range
// requests are clamped, never dropped, so the view and the PTY agree.
func TestClampBrowserSize(t *testing.T) {
	cases := []struct {
		cols, rows int
		wantCols   int
		wantRows   int
	}{
		{80, 24, 80, 24},
		{1, 1, terminalwire.MinCols, terminalwire.MinRows},
		{1000, 500, terminalwire.MaxCols, terminalwire.MaxRows},
		{-5, 0, terminalwire.MinCols, terminalwire.MinRows},
	}
	for _, test := range cases {
		cols, rows := terminalwire.ClampSize(test.cols, test.rows)
		if cols != test.wantCols || rows != test.wantRows {
			t.Errorf("clampSize(%d, %d) = (%d, %d), want (%d, %d)",
				test.cols, test.rows, cols, rows, test.wantCols, test.wantRows)
		}
	}
}
