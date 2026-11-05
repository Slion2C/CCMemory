package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"
)

// TestWorkerCancelMidPasteStopsAgentAndReleasesResources cancels a worker while
// a browser paste is half-sent. The worker context stands in for a failing test
// that reaches Cleanup. The worker must stop its own Agent child, close the PTY
// and endpoint, release the session lock, and return from runWithIOContext.
func TestWorkerCancelMidPasteStopsAgentAndReleasesResources(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	spec := terminal.Spec{
		Key:        strings.Repeat("c3", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
		Writable:   false,
	}
	specPath := writeLaunchSpec(t, dir, spec)
	pidPath := filepath.Join(dir, "agent.pid")
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	t.Setenv("AGENTREPO_FAKE_AGENT_PID", pidPath)

	h := startWorkerHandle(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, h.out, "FAKE-READY")

	conn, _ := dialWorker(t, specPath)
	defer conn.CloseNow()
	drainHandshake(t, conn, false)
	sendMode(t, conn, true)
	readModeControl(t, conn)
	// Half a paste: no Enter, so the Agent is mid-line when cancellation hits.
	sendBinary(t, conn, "half-typed-paste-")

	pid := waitForPIDFile(t, pidPath)
	if pidGoneWithin(pid, 200*time.Millisecond) {
		t.Fatalf("Agent pid %d is not running before cancellation", pid)
	}

	h.cancel()
	select {
	case <-h.exited:
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not return after cancellation")
	}
	// Any error is acceptable here: it reports the cancelled Agent exit. What
	// matters is that runWithIOContext returned.
	t.Logf("worker returned after cancel: %v", <-h.done)

	if !pidGoneWithin(pid, 10*time.Second) {
		t.Fatalf("Agent pid %d still running after cancellation", pid)
	}
	if _, err := os.Stat(records.EndpointPathFor(specPath)); !os.IsNotExist(err) {
		t.Fatalf("endpoint file still present after cancellation: %v", err)
	}
	lock, err := records.HoldSessionLock(spec.Key, specPath)
	if err != nil {
		t.Fatalf("session lock still held after cancellation: %v", err)
	}
	records.ReleaseSessionLock(lock)
	waitForStatus(t, specPath, terminal.StatusExited)

	// The browser connection must end. Frames queued before cancellation may
	// still be delivered, so read until the connection reports an error.
	ctx, cancelRead := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRead()
	for i := 0; i < 1000; i++ {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
	}
	t.Fatal("browser connection still open after cancellation")
}

// TestWorkerCleanupStopsWorkerWhenTestAbortsEarly exercises the Cleanup path
// that a Fatal in the middle of a test takes. t.SkipNow runs Cleanup through
// runtime.Goexit exactly as t.Fatal does, but does not fail the parent test. The
// parent then checks that the worker's Agent, endpoint and lock are gone and
// that its goroutine returned.
func TestWorkerCleanupStopsWorkerWhenTestAbortsEarly(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	spec := terminal.Spec{
		Key:        strings.Repeat("c4", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
		Writable:   false,
	}
	specPath := writeLaunchSpec(t, dir, spec)
	pidPath := filepath.Join(dir, "agent.pid")
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	t.Setenv("AGENTREPO_FAKE_AGENT_PID", pidPath)

	var h *workerHandle
	var pid int
	t.Run("aborted", func(sub *testing.T) {
		h = startWorkerHandle(sub, specPath)
		waitForStatus(sub, specPath, terminal.StatusRunning)
		waitForOutput(sub, h.out, "FAKE-READY")
		conn, _ := dialWorker(sub, specPath)
		defer conn.CloseNow()
		drainHandshake(sub, conn, false)
		pid = waitForPIDFile(sub, pidPath)
		sub.SkipNow() // same Goexit + Cleanup path as a Fatal
	})

	select {
	case <-h.exited:
	case <-time.After(20 * time.Second):
		t.Fatal("worker goroutine did not return after the test aborted")
	}
	if !pidGoneWithin(pid, 10*time.Second) {
		t.Fatalf("Agent pid %d still running after the test aborted", pid)
	}
	if _, err := os.Stat(records.EndpointPathFor(specPath)); !os.IsNotExist(err) {
		t.Fatalf("endpoint file still present after the test aborted: %v", err)
	}
	lock, err := records.HoldSessionLock(spec.Key, specPath)
	if err != nil {
		t.Fatalf("session lock still held after the test aborted: %v", err)
	}
	records.ReleaseSessionLock(lock)
}

// waitForPIDFile waits for the fake Agent to record its pid.
func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fake Agent never wrote its pid to %s", path)
	return 0
}

// pidGoneWithin reports whether pid has gone within the given wait. On Windows
// a process handle from FindProcess can be waited on; on other platforms the
// process is probed with signal 0.
func pidGoneWithin(pid int, within time.Duration) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	defer func() { _ = p.Release() }()
	deadline := time.Now().Add(within)
	if runtime.GOOS == "windows" {
		waited := make(chan struct{})
		go func() {
			_, _ = p.Wait()
			close(waited)
		}()
		select {
		case <-waited:
			return true
		case <-time.After(within):
			return false
		}
	}
	for {
		if err := p.Signal(syscall.Signal(0)); err != nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
