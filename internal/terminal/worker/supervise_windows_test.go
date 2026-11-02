//go:build windows

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	terminal "agentrepo/internal/terminal"

	"golang.org/x/sys/windows"
)

// TestWorkerCrashReapsAgentTree is ticket #13's real-process contract: the
// worker joins itself to a KILL_ON_JOB_CLOSE Job Object before the Agent runs,
// so killing the worker (the same outcome as a crash, closing its console
// window, or TerminateProcess) must terminate the Agent child too.
//
// WaitForSingleObject is the orphan check: the Agent's process handle only
// becomes signaled when the Agent has actually terminated. No tasklist or
// output parsing is involved.
func TestWorkerCrashReapsAgentTree(t *testing.T) {
	if testing.Short() {
		t.Skip("Windows Job Object integration")
	}
	dir := t.TempDir()
	cwd := t.TempDir()
	pidPath := filepath.Join(dir, "agent.pid")
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID:         strings.Repeat("c", 32),
		Key:        "crash-test",
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        cwd,
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})

	workerLog, err := os.Create(filepath.Join(dir, "worker.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer workerLog.Close()

	// A real worker process: the test binary runs TestWorkerHelper, which calls
	// the production Run entry point. The fake Agent is long-running and writes
	// its PID so the test can observe the actual process.
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerHelper$")
	cmd.Env = append(os.Environ(),
		"AGENTREPO_TEST_SPEC="+specPath,
		"AGENTREPO_FAKE_AGENT=hang",
		"AGENTREPO_FAKE_AGENT_PID="+pidPath,
		"AGENTREPO_WORKER_STDIO=1",
	)
	cmd.Stdout = workerLog
	cmd.Stderr = workerLog
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()

	pid := waitForAgentPID(t, pidPath, workerLog.Name())
	agent, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE,
		false, uint32(pid))
	if err != nil {
		t.Fatalf("open Agent process %d: %v", pid, err)
	}
	defer windows.CloseHandle(agent)
	// Cleanup safety net: if the Job Object contract regresses, the detached fake
	// Agent must not survive this test as an orphan.
	defer func() { _ = windows.TerminateProcess(agent, 1) }()

	// The Agent must be alive while the worker is alive; otherwise the reaping
	// assertion below could pass for the wrong reason.
	status, err := windows.WaitForSingleObject(agent, 0)
	if err != nil {
		t.Fatalf("probe Agent liveness: %v", err)
	}
	if status != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("Agent was not alive before the crash: wait status=%d", status)
	}

	// Kill only the worker. The Job Object closing is what must reap the Agent.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = cmd.Process.Wait()

	status, err = windows.WaitForSingleObject(agent, 10000)
	if err != nil {
		t.Fatalf("wait for Agent reaping: %v", err)
	}
	if status != windows.WAIT_OBJECT_0 {
		t.Fatalf("Agent survived the worker crash (orphan), wait status=%d", status)
	}
	const stillActive = 259
	var exitCode uint32
	if err := windows.GetExitCodeProcess(agent, &exitCode); err != nil {
		t.Fatalf("read Agent exit code: %v", err)
	}
	if exitCode == stillActive {
		t.Fatalf("Agent is still active after the worker crash (exit code %d)", exitCode)
	}
	t.Logf("Agent %d terminated with exit code %d after the worker crash", pid, exitCode)

	// The worker log proves supervision was active before the Agent started; if
	// the Job Object had failed, the worker would have refused the launch.
	logData, err := os.ReadFile(workerLog.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "Job Object 监督就绪") {
		t.Fatalf("worker did not establish supervision before starting the Agent:\n%s", logData)
	}
}

// waitForAgentPID waits for the fake Agent to publish its PID. A missing PID
// means the Agent never started, so the worker log is surfaced in the failure.
func waitForAgentPID(t *testing.T, pidPath, workerLog string) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidPath)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	data, _ := os.ReadFile(workerLog)
	t.Fatalf("fake Agent did not start: %s", data)
	return 0
}
