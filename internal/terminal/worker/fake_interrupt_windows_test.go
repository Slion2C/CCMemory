//go:build windows

package worker

import "golang.org/x/sys/windows"

// A hidden test launcher can inherit Ctrl+C-ignore from its parent. Notify
// registers a handler but does not clear that separate inherited console flag.
// The cooked fixture explicitly owns its signal contract before saying READY.
func configureFakeInterrupt() error {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")
	ok, _, err := proc.Call(0, 0)
	if ok == 0 {
		return err
	}
	return nil
}
