package worker

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"

	"golang.org/x/term"
)

// withCLI records the executable descriptor a real launch captures at Build time.
func withCLI(spec terminal.Spec) terminal.Spec {
	if spec.CLI.Name != "" {
		return spec
	}
	switch spec.Agent {
	case codex.CodexAgent:
		spec.CLI = codex.CLI
	case claude.Agent:
		spec.CLI = claude.CLI
	}
	return spec
}

func writeLaunchSpec(t *testing.T, dir string, spec terminal.Spec) string {
	t.Helper()
	spec = withCLI(spec)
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

func readLaunchState(t *testing.T, specPath string) (terminal.State, bool) {
	t.Helper()
	data, err := os.ReadFile(records.StatePathFor(specPath))
	if err != nil {
		return terminal.State{}, false
	}
	var state terminal.State
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("state file %s is not JSON: %v", records.StatePathFor(specPath), err)
	}
	return state, true
}

func waitForStatus(t *testing.T, specPath, want string) terminal.State {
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
	return terminal.State{}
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
	WriteTestFile(t, transcript, `{"type":"session_meta","payload":{"id":"`+testSessionID+`"}}`+"\n")
	before := hashBytes(t, transcript)

	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	t.Setenv("AGENTREPO_WORKER_STDIO", "")
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID:         strings.Repeat("a", 32),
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
	go func() { done <- runWithIO(specPath, inReader, out) }()

	waitForStatus(t, specPath, terminal.StatusRunning)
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

	state := waitForStatus(t, specPath, terminal.StatusExited)
	if state.Error != "" {
		t.Fatalf("clean exit recorded an error: %+v", state)
	}
	if after := hashBytes(t, transcript); after != before {
		t.Fatal("worker changed the native transcript bytes")
	}

	// Ticket #13: the worker log is the post-mortem artifact. It names the Agent
	// command, the working directory and the Agent exit code.
	logData, err := os.ReadFile(filepath.Join(dir, "logs", strings.Repeat("a", 32)+".log"))
	if err != nil {
		t.Fatalf("worker log is missing: %v", err)
	}
	for _, want := range []string{"Agent 命令", cwd, "exit code=0"} {
		if !strings.Contains(string(logData), want) {
			t.Fatalf("worker log does not mention %q:\n%s", want, logData)
		}
	}
}

func TestWorkerMissingWorkingDirectoryFailsReadably(t *testing.T) {
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("34", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        filepath.Join(t.TempDir(), "gone"),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
	})
	err := runWithIO(specPath, strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("worker accepted a missing working directory")
	}
	state, ok := readLaunchState(t, specPath)
	if !ok || state.Status != terminal.StatusFailed {
		t.Fatalf("state = %+v, present = %v", state, ok)
	}
	if !strings.Contains(state.Error, "工作目录") {
		t.Fatalf("error is not readable: %q", state.Error)
	}
}

func TestWorkerMissingExecutableFailsReadably(t *testing.T) {
	dir := t.TempDir()
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("56", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: filepath.Join(t.TempDir(), "missing", "codex.exe"),
	})
	err := runWithIO(specPath, strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("worker accepted a missing executable")
	}
	state, ok := readLaunchState(t, specPath)
	if !ok || state.Status != terminal.StatusFailed {
		t.Fatalf("state = %+v, present = %v", state, ok)
	}
	if !strings.Contains(state.Error, "可执行文件") {
		t.Fatalf("error is not readable: %q", state.Error)
	}
}

// TestJobObjectFailureRefusesLaunchAndIsDiagnosable pins ticket #13's refusal
// contract: if process-tree supervision cannot be established the worker must
// not start the Agent, must report a failed launch (the state file is what
// /api/status and the UI read), and must leave a readable reason in the worker
// log under <data-dir>/logs.
func TestJobObjectFailureRefusesLaunchAndIsDiagnosable(t *testing.T) {
	dir := t.TempDir()
	cwd := t.TempDir()
	startedMarker := filepath.Join(dir, "agent-started.pid")
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	t.Setenv("AGENTREPO_FAKE_AGENT_PID", startedMarker)

	id := strings.Repeat("13", 16)
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID:         id,
		Key:        strings.Repeat("13", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        cwd,
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})

	original := protectWorker
	protectWorker = func() error { return errors.New("注入的 Job Object 建立失败") }
	t.Cleanup(func() { protectWorker = original })

	inReader, inWriter := io.Pipe()
	defer inWriter.Close()
	out := &lockedBuffer{}
	err := runWithIO(specPath, inReader, out)
	if err == nil {
		t.Fatal("worker started the Agent without process-tree supervision")
	}
	for _, want := range []string{"进程树监督", "注入的 Job Object 建立失败"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("worker error %q does not mention %q", err, want)
		}
	}
	state, ok := readLaunchState(t, specPath)
	if !ok || state.Status != terminal.StatusFailed {
		t.Fatalf("state = %+v, present = %v", state, ok)
	}
	if !strings.Contains(state.Error, "进程树监督") {
		t.Fatalf("state error is not readable: %q", state.Error)
	}
	if _, err := os.Stat(startedMarker); !os.IsNotExist(err) {
		t.Fatalf("Agent process started despite failing supervision: %v", err)
	}

	logData, err := os.ReadFile(filepath.Join(dir, "logs", id+".log"))
	if err != nil {
		t.Fatalf("worker log is missing: %v", err)
	}
	logText := string(logData)
	for _, want := range []string{"Agent 命令", cwd, "Job Object", "注入的 Job Object 建立失败", terminal.StatusFailed} {
		if !strings.Contains(logText, want) {
			t.Fatalf("worker log does not mention %q:\n%s", want, logText)
		}
	}
}

// TestWorkerHelper is not a unit test: the Windows crash test starts this test
// binary as a real worker process so the Job Object can be exercised across
// process boundaries. Run (not runWithIO) keeps the production entry point in
// the test.
func TestWorkerHelper(t *testing.T) {
	specPath := os.Getenv("AGENTREPO_TEST_SPEC")
	if specPath == "" {
		t.Skip("only runs as a worker subprocess")
	}
	if err := Run(specPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// TestFakeAgentProcess is not a unit test: the worker launches this same test
// binary as if it were codex or claude. Keeping the fake in-process means the
// automated suite never needs a real Agent login or model call.
func TestFakeAgentProcess(t *testing.T) {
	mode := os.Getenv("AGENTREPO_FAKE_AGENT")
	if mode == "" {
		t.Skip("only runs when the worker starts the fake agent")
	}
	// Test-only seam for the two-token worker channel: the fake Agent records
	// the minimum-privilege hook token it was injected with, so tests can prove
	// that token cannot touch the control plane.
	if path := os.Getenv("AGENTREPO_FAKE_HOOK_TOKEN_FILE"); path != "" {
		_ = os.WriteFile(path, []byte(os.Getenv("AGENTREPO_HOOK_TOKEN")), 0o600)
	}
	if pidPath := os.Getenv("AGENTREPO_FAKE_AGENT_PID"); pidPath != "" {
		_ = os.WriteFile(pidPath, []byte(fmt.Sprint(os.Getpid())), 0o600)
	}
	if mode == "ctrl-c-raw" {
		state, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		defer term.Restore(int(os.Stdin.Fd()), state)
		fmt.Println("FAKE-READY")
		reader := bufio.NewReader(os.Stdin)
		var line strings.Builder
		for {
			b, err := reader.ReadByte()
			if err != nil {
				t.Fatal(err)
			}
			switch b {
			case 3:
				fmt.Println("FAKE-RAW-INTERRUPT:03")
			case '\r', '\n':
				if line.String() == "quit" {
					fmt.Println("FAKE-BYEBYE")
					return
				}
				fmt.Println("ECHO:" + line.String())
				line.Reset()
			default:
				line.WriteByte(b)
			}
		}
	}
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	if err := configureFakeInterrupt(); err != nil {
		t.Fatal(err)
	}
	interrupted := make(chan struct{})
	go func() {
		for range interrupts {
			fmt.Println("FAKE-SIGINT")
			if mode == "ctrl-c" {
				close(interrupted)
				// Unix may restart the cooked read instead of returning EOF.
				time.Sleep(300 * time.Millisecond)
				os.Exit(0)
			}
		}
	}()
	fmt.Println("FAKE-READY")
	if mode == "hang" {
		// Deliberately never reads stdin and leaves the console: closing the PTY
		// must not be a reason for this process to exit, so the crash test can
		// only pass when the Job Object reaps it.
		if err := detachFromConsole(); err != nil {
			fmt.Fprintln(os.Stderr, "detach from console:", err)
			os.Exit(1)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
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
	// This cooked fixture expects the console's interrupt event; the separate
	// raw fixture above instead interprets Ctrl+C as a terminal key.
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		raw := scanner.Text()
		line := strings.TrimSpace(raw)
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
			// The byte-exact receipt: length and full SHA-256 of the raw line the
			// Agent read. It is 73 columns, so ConPTY never wraps it, unlike the
			// echoed payload, which wraps at the console width.
			sum := sha256.Sum256([]byte(raw))
			fmt.Printf("RECV:%d %s\n", len(raw), hex.EncodeToString(sum[:]))
		}
	}
	if mode == "ctrl-c" {
		// A Windows console read is aborted by the Ctrl+C event, so the scanner
		// can end before the queued interrupt is observed. Keep the process
		// alive briefly so the signal path (the point of the test) can print.
		select {
		case <-interrupted:
		case <-time.After(5 * time.Second):
			t.Fatal("console read ended without an interrupt")
		}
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
