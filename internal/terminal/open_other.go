//go:build !windows

package terminal

import "errors"

// openTerminal is intentionally not wired for non-Windows systems in M1.0.
func openTerminal(self, specPath string) error {
	return errors.New("此系统尚未支持自动打开原生终端窗口；请在原生终端中运行 AgentRepo")
}

// OpenHidden is the test-only hidden opener. M1.0's automated acceptance runs on
// Windows; on other systems the mode is unavailable rather than pretending to
// hide a window that cannot be opened there.
func OpenHidden(self, specPath string) error {
	return errors.New("隐藏终端模式仅在 Windows 上可用")
}
