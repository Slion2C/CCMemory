//go:build windows

package runner

import (
	"os/exec"
	"syscall"
)

func hideWorkspaceInitCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
