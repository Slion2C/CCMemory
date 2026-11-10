//go:build !windows

package handoffadapter

import (
	"os/exec"
	"syscall"
)

// configureAgentCommand starts the Agent in its own process group and replaces
// the default single-process cancel with a group kill.
func configureAgentCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return terminateAgentTree(cmd) }
}

func terminateAgentTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// Negative pid signals the whole process group.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
	return nil
}
