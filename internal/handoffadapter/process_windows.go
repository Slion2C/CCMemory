//go:build windows

package handoffadapter

import (
	"os/exec"
	"strconv"
	"syscall"
)

const (
	createNoWindow        = 0x08000000
	createNewProcessGroup = 0x00000200
)

// configureAgentCommand puts the summary or target Agent in its own process
// group and replaces the default single-process cancel with a whole-tree
// taskkill.
func configureAgentCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createNewProcessGroup,
	}
	cmd.Cancel = func() error { return terminateAgentTree(cmd) }
}

func terminateAgentTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	killer := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	killer.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	_ = killer.Run()
	// The root process may already be gone; its descendants are what mattered.
	_ = cmd.Process.Kill()
	return nil
}
