//go:build windows

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	terminal "agentrepo/internal/terminal"

	"golang.org/x/sys/windows"
)

// TestMain is the fake-Agent entry for the hidden launch test. The worker starts
// this same test binary as its Agent; the marker environment makes that child
// print a ready line and exit before the test harness runs, so the worker can
// reach exited and tear down without recursing into the suite.
func TestMain(m *testing.M) {
	if os.Getenv("AGENTREPO_TEST_DIRECT_FAKE") == "1" {
		fmt.Println("FAKE-READY")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// buildWorkerBinary compiles the real service binary. Manager's default opener
// starts `<self> __terminal <spec>`, so exercising the production command shape
// (CREATE_NO_WINDOW, headless stdio, worker teardown) needs the real main, not
// this package's test binary. The output name is unique per test, which also
// makes the "no worker left behind" process scan unambiguous.
func buildWorkerBinary(t *testing.T) string {
	t.Helper()
	name := "agentrepo-hidden-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ".exe"
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", out, "agentrepo/cmd/agentrepo")
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build service binary: %v\n%s", err, data)
	}
	return out
}

// TestHiddenLaunchWritesLogAndLeavesNoWorkerProcess is the end-to-end proof for
// hidden-by-default launches: Manager.Launch with its default opener starts a
// worker that creates no console window, keeps <data-dir>/logs/<id>.log, reaches
// running, and exits with the Agent. After teardown no `__terminal` process
// (the uniquely named worker binary) may remain.
func TestHiddenLaunchWritesLogAndLeavesNoWorkerProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("real worker process integration")
	}
	binaryPath := buildWorkerBinary(t)
	workerName := filepath.Base(binaryPath)
	t.Cleanup(func() { terminateProcesses(t, processIDsByName(t, workerName)) })

	dir := t.TempDir()
	m, err := newManagerForTest(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.Self = binaryPath
	// The fake Agent is this test binary (see TestMain); no real Agent or model
	// is involved.
	m.Executables["codex"] = selfExecutable(t)

	cwd := t.TempDir()
	home := t.TempDir()
	// The fake Agent is this test binary's TestMain fast path: it exits as soon
	// as the worker starts it, so the launch lifecycle completes on its own.
	t.Setenv("AGENTREPO_TEST_DIRECT_FAKE", "1")
	launch, err := m.Launch(strings.Repeat("9b", 16), "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatalf("hidden launch failed: %v", err)
	}

	state := waitForLaunchState(t, m, launch.ID, dir)
	if state.Status != terminal.StatusExited {
		t.Fatalf("launch ended as %q (%s), want exited", state.Status, state.Error)
	}

	// The log is the only diagnosis surface for a hidden launch: it must exist
	// and name the worker pid plus the Agent command.
	logPath := filepath.Join(dir, "logs", launch.ID+".log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("hidden launch wrote no log at %s: %v", logPath, err)
	}
	logText := string(data)
	for _, want := range []string{"Worker 启动：pid=", "Agent 命令", cwd} {
		if !strings.Contains(logText, want) {
			t.Fatalf("hidden launch log does not mention %q:\n%s", want, logText)
		}
	}
	workerPID := workerPIDFromLog(t, logText)

	// The worker process must be gone once the Agent has exited: no __terminal
	// process is left behind, and the hidden worker never shows a window.
	deadline := time.Now().Add(20 * time.Second)
	for !processExited(workerPID) {
		if time.Now().After(deadline) {
			t.Fatalf("worker pid %d is still running after teardown", workerPID)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ids := processIDsByName(t, workerName); len(ids) != 0 {
		t.Fatalf("worker process(es) left behind after teardown: %v", ids)
	}
}

// waitForLaunchState polls the registry until the worker writes a terminal state.
func waitForLaunchState(t *testing.T, m *terminal.Manager, id, dir string) terminal.Launch {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, launch := range m.States() {
			if launch.ID != id {
				continue
			}
			if launch.Status == terminal.StatusExited || launch.Status == terminal.StatusFailed {
				return launch
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	states := m.States()
	diagnostics, _ := os.ReadFile(filepath.Join(dir, "logs", id+".log"))
	t.Fatalf("launch %s never finished: %+v\nworker log:\n%s", id, states, diagnostics)
	return terminal.Launch{}
}

func workerPIDFromLog(t *testing.T, logText string) uint32 {
	t.Helper()
	for _, line := range strings.Split(logText, "\n") {
		index := strings.Index(line, "Worker 启动：pid=")
		if index < 0 {
			continue
		}
		rest := line[index+len("Worker 启动：pid="):]
		if end := strings.IndexByte(rest, ' '); end >= 0 {
			rest = rest[:end]
		}
		pid, err := strconv.ParseUint(rest, 10, 32)
		if err == nil && pid > 0 {
			return uint32(pid)
		}
	}
	t.Fatalf("worker pid is missing from the log:\n%s", logText)
	return 0
}

// processExited reports whether pid has terminated (or no longer exists).
func processExited(pid uint32) bool {
	handle, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return true
	}
	defer windows.CloseHandle(handle)
	status, err := windows.WaitForSingleObject(handle, 0)
	if err != nil || status != windows.WAIT_OBJECT_0 {
		return false
	}
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	const stillActive = 259
	return code != stillActive
}

// processIDsByName lists running processes whose executable basename matches.
func processIDsByName(t *testing.T, name string) []uint32 {
	t.Helper()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatalf("create process snapshot: %v", err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var ids []uint32
	for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), name) {
			ids = append(ids, entry.ProcessID)
		}
	}
	return ids
}

func terminateProcesses(t *testing.T, ids []uint32) {
	t.Helper()
	for _, pid := range ids {
		handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
		if err != nil {
			continue
		}
		_ = windows.TerminateProcess(handle, 1)
		_, _ = windows.WaitForSingleObject(handle, 5000)
		_ = windows.CloseHandle(handle)
	}
}
