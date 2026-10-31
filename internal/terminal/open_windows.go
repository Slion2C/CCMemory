//go:build windows

package terminal

import (
	"os/exec"
	"syscall"
)

// createNewConsole is the Windows flag that gives the worker its own window.
const createNewConsole = 0x00000010

// openTerminal starts the worker subcommand in a new native console. The
// worker opens CONIN$ / CONOUT$ itself because Go's STARTF_USESTDHANDLES means
// the inherited handles do not belong to the new console.
func openTerminal(self, specPath string) error {
	cmd := exec.Command(self, "__terminal", specPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewConsole}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
