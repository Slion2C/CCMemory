//go:build windows

package worker

import (
	"golang.org/x/sys/windows"
)

// detachFromConsole detaches the fake Agent from its ConPTY console. The crash
// test needs this: without it, Windows terminates console-attached children
// with STATUS_CONTROL_C_EXIT when the worker dies, which would make the test
// pass even without a Job Object. A detached process can only be reaped by the
// Job Object.
func detachFromConsole() error {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("FreeConsole")
	ok, _, err := proc.Call()
	if ok == 0 {
		return err
	}
	return nil
}
