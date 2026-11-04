//go:build !windows && !linux

package terminal

import (
	"errors"
)

// OpenHidden is the default opener. M1.0's terminal is Windows-only: on other
// systems launches fail readably instead of silently doing nothing.
func OpenHidden(self, specPath string) error {
	return errors.New("M1.0 的终端仅在 Windows 上可用；此系统尚未支持启动终端 Worker")
}

// OpenNative is the opt-in visible-console opener; it is not wired for
// non-Windows systems in M1.0 either.
func OpenNative(self, specPath string) error {
	return errors.New("此系统尚未支持打开原生终端窗口；请在原生终端中运行 AgentRepo")
}
