package terminal

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/term"
)

func writeLaunchSpec(t *testing.T, dir string, spec Spec) string {
	t.Helper()
	if spec.ID == "" {
		spec.ID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	}
	if spec.Created.IsZero() {
		spec.Created = time.Now().UTC()
	}
	launches := filepath.Join(dir, "launches")
	if err := os.MkdirAll(launches, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(launches, spec.ID+".json")
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readLaunchState(t *testing.T, specPath string) (State, bool) {
	t.Helper()
	data, err := os.ReadFile(statePathFor(specPath))
	if err != nil {
		return State{}, false
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("state file %s is not JSON: %v", statePathFor(specPath), err)
	}
	return state, true
}

func waitForStatus(t *testing.T, specPath, want string) State {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if state, ok := readLaunchState(t, specPath); ok && state.Status == want {
			return state
		}
		time.Sleep(20 * time.Millisecond)
	}
	state, _ := readLaunchState(t, specPath)
	t.Fatalf("launch never reached %q; last state = %+v", want, state)
	return State{}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func waitForOutput(t *testing.T, out *lockedBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("output never contained %q; got %q", want, out.String())
}

func hashBytes(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestWorkerOwnsOnePTYAndReportsLifecycle is the process seam: a fake Agent
// (this test binary in a special mode) proves the worker reaches running, wires
// console input/output through a real PTY, reports exited, and leaves the
// native transcript byte-identical.
func TestWorkerOwnsOnePTYAndReportsLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	cwd := t.TempDir()
	home := t.TempDir()
	transcript := filepath.Join(home, "sessions", "2026", "10", "31", "rollout.jsonl")
	writeTestFile(t, transcript, `{"type":"session_meta","payload":{"id":"`+testSessionID+`"}}`+"\n")
	before := hashBytes(t, transcript)

	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	specPath := writeLaunchSpec(t, dir, Spec{
		Key:        strings.Repeat("12", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        cwd,
		Home:       home,
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})

	inReader, inWriter := io.Pipe()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- RunWithIO(specPath, inReader, out) }()

	waitForStatus(t, specPath, StatusRunning)
	if _, err := inWriter.Write([]byte("hello\r")); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, out, "ECHO:hello")

	if _, err := inWriter.Write([]byte("quit\r")); err != nil {
		t.Fatal(err)
	}
	_ = inWriter.Close()
	select {
	case err := <-done:
		if err != nil {
			state, _ := readLaunchState(t, specPath)
			t.Fatalf("worker exited with error: %v (state %+v, output %q)", err, state, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("worker did not exit; output %q", out.String())
	}

	state := waitForStatus(t, specPath, StatusExited)
	if state.Error != "" {
		t.Fatalf("clean exit recorded an error: %+v", state)
	}
	if after := hashBytes(t, transcript); after != before {
		t.Fatal("worker changed the native transcript bytes")
	}
}

func TestWorkerMissingWorkingDirectoryFailsReadably(t *testing.T) {
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, Spec{
		Key:        strings.Repeat("34", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        filepath.Join(t.TempDir(), "gone"),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
	})
	err := RunWithIO(specPath, strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("worker accepted a missing working directory")
	}
	state, ok := readLaunchState(t, specPath)
	if !ok || state.Status != StatusFailed {
		t.Fatalf("state = %+v, present = %v", state, ok)
	}
	if !strings.Contains(state.Error, "工作目录") {
		t.Fatalf("error is not readable: %q", state.Error)
	}
}

func TestWorkerMissingExecutableFailsReadably(t *testing.T) {
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, Spec{
		Key:        strings.Repeat("56", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: filepath.Join(t.TempDir(), "missing", "codex.exe"),
	})
	err := RunWithIO(specPath, strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("worker accepted a missing executable")
	}
	state, ok := readLaunchState(t, specPath)
	if !ok || state.Status != StatusFailed {
		t.Fatalf("state = %+v, present = %v", state, ok)
	}
	if !strings.Contains(state.Error, "可执行文件") {
		t.Fatalf("error is not readable: %q", state.Error)
	}
}

// TestFakeAgentProcess is not a unit test: the worker launches this same test
// binary as if it were codex or claude. Keeping the fake in-process means the
// automated suite never needs a real Agent login or model call.
func TestFakeAgentProcess(t *testing.T) {
	mode := os.Getenv("AGENTREPO_FAKE_AGENT")
	if mode == "" {
		t.Skip("only runs when the worker starts the fake agent")
	}
	fmt.Println("FAKE-READY")
	if mode == "exit" {
		os.Exit(0)
	}
	if mode == "flood-small" {
		// Slightly more than the 1 MiB replay window, with a marker at the very
		// beginning that must fall out of the rolling buffer.
		fmt.Print("REPLAY-START")
		writeFakeFlood(26)
		fmt.Println("FLOOD-END")
	}
	// Ctrl+C arrives through the PTY as the console's interrupt event. A real
	// Agent traps it (or dies); the fake reports it and keeps running so the
	// test can prove both delivery and continued liveness.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	go func() {
		for range interrupts {
			fmt.Println("FAKE-SIGINT")
			if mode == "ctrl-c" {
				// Let the worker relay the marker, then exit so the test can
				// observe the worker reporting a clean Agent exit.
				time.Sleep(300 * time.Millisecond)
				os.Exit(0)
			}
		}
	}()
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch line {
		case "quit":
			fmt.Println("FAKE-BYEBYE")
			return
		case "flood":
			// Far beyond any per-client queue or socket buffer, so a client
			// that never reads is dropped by backpressure.
			writeFakeFlood(140)
			fmt.Println("FLOOD-END")
		case "size":
			// The stty-size equivalent for a Windows ConPTY: query the console
			// attached to the fake Agent's standard streams.
			cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
			if err != nil {
				fmt.Printf("SIZE-ERROR:%v\n", err)
				continue
			}
			fmt.Printf("SIZE:%d %d\n", cols, rows)
		default:
			fmt.Println("ECHO:" + line)
		}
	}
	if mode == "ctrl-c" {
		// A Windows console read is aborted by the Ctrl+C event, so the scanner
		// can end before the queued interrupt is observed. Keep the process
		// alive briefly so the signal path (the point of the test) can print.
		<-time.After(5 * time.Second)
	}
}

// writeFakeFlood emits blocks of roughly 60 KiB; 26 blocks exceed the replay
// window and 140 blocks exceed every buffer in the read-only test path.
func writeFakeFlood(blocks int) {
	block := strings.Repeat("x", 60000) + "\n"
	for i := 0; i < blocks; i++ {
		fmt.Print(block)
	}
}
