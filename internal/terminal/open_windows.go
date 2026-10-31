//go:build windows

package terminal

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

const (
	// createNewConsole gives the worker its own visible console window. It is
	// only used by the opt-in --native-terminal mode.
	createNewConsole = 0x00000010
	// createNoWindow suppresses a console entirely. This is the default mode:
	// the browser terminal is the primary surface, so a launch must never pop a
	// native window on its own.
	createNoWindow = 0x08000000
)

// OpenHidden starts the worker without any console window. The worker keeps the
// headless stdio seam and writes its diagnostics to <data-dir>/logs/<id>.log.
// This is the default opener: the web terminal is where a launch is watched and
// operated.
func OpenHidden(self, specPath string) error {
	return startWorker(hiddenConsoleCommand(self, specPath))
}

// OpenNative starts the worker in a new native console. It restores the
// pre-change behaviour and is wired only by --native-terminal; the web terminal
// still shares the same PTY and the same Agent process.
func OpenNative(self, specPath string) error {
	return startWorker(newConsoleCommand(self, specPath))
}

// newConsoleCommand is the opt-in visible-console launch command. It is split
// from OpenNative so tests can assert the visible-console flags without opening
// a window.
func newConsoleCommand(self, specPath string) *exec.Cmd {
	cmd := exec.Command(self, "__terminal", specPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewConsole}
	// A visible launch must be visible even if the parent environment happens to
	// carry the headless test seam.
	cmd.Env = withoutWorkerStdio(os.Environ())
	return cmd
}

// hiddenConsoleCommand is the default launch command. CREATE_NO_WINDOW prevents
// any console window; AGENTREPO_WORKER_STDIO=1 keeps the worker on the headless
// stdio path instead of trying to open CONIN$ / CONOUT$.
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
