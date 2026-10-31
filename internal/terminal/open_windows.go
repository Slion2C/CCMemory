//go:build windows

package terminal

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

const (
	// createNewConsole gives the worker its own visible console window.
	createNewConsole = 0x00000010
	// createNoWindow suppresses a console entirely. It is used only by the
	// test-only hidden mode, which also enables the headless stdio seam.
	createNoWindow = 0x08000000
)

// openTerminal starts the worker subcommand in a new native console. The worker
// opens CONIN$ / CONOUT$ itself because Go's STARTF_USESTDHANDLES means the
// inherited handles do not belong to the new console.
func openTerminal(self, specPath string) error {
	return startWorker(newConsoleCommand(self, specPath))
}

// OpenHidden is the test-only worker opener: no console window is created and
// the worker uses the existing AGENTREPO_WORKER_STDIO headless seam. Manual
// launches keep calling openTerminal, so a user still gets the native window.
func OpenHidden(self, specPath string) error {
	return startWorker(hiddenConsoleCommand(self, specPath))
}

// newConsoleCommand is the normal manual launch command. It is split from
// Start so tests can assert the visible-console flags without opening a window.
func newConsoleCommand(self, specPath string) *exec.Cmd {
	cmd := exec.Command(self, "__terminal", specPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewConsole}
	// A normal manual launch must be visible even if the parent environment
	// happens to carry the headless test seam.
	cmd.Env = withoutWorkerStdio(os.Environ())
	return cmd
}

// hiddenConsoleCommand is the automation-only launch command. CREATE_NO_WINDOW
// prevents any console window; AGENTREPO_WORKER_STDIO=1 keeps the worker on the
// headless stdio path instead of trying to open CONIN$ / CONOUT$.
func hiddenConsoleCommand(self, specPath string) *exec.Cmd {
	cmd := exec.Command(self, "__terminal", specPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	cmd.Env = withWorkerStdio(os.Environ())
	return cmd
}

// withWorkerStdio replaces any inherited AGENTREPO_WORKER_STDIO value so the
// hidden worker cannot accidentally take the native-console path.
func withWorkerStdio(env []string) []string {
	return append(withoutWorkerStdio(env), "AGENTREPO_WORKER_STDIO=1")
}

func withoutWorkerStdio(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, pair := range env {
		if strings.HasPrefix(strings.ToUpper(pair), "AGENTREPO_WORKER_STDIO=") {
			continue
		}
		out = append(out, pair)
	}
	return out
}

func startWorker(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
