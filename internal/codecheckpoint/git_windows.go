//go:build windows

package codecheckpoint

import (
	"os/exec"
	"syscall"
)

func hideGitCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
