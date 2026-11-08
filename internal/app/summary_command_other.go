//go:build !windows

package app

import (
	"os/exec"
	"syscall"
)

// configureSummaryCommand starts the summary Agent in its own process group and
// replaces the default single-process cancel with a group kill.
func configureSummaryCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return terminateSummaryTree(cmd) }
}

func terminateSummaryTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// Negative pid signals the whole process group.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
	return nil
}
