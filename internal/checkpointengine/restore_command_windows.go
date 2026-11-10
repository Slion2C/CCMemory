//go:build windows

package checkpointengine

import (
	"os/exec"
	"syscall"
)

func hideRestoreCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
