//go:build !windows

package terminal

import "errors"

// openTerminal is intentionally not wired for non-Windows systems in M1.0.
func openTerminal(self, specPath string) error {
	return errors.New("此系统尚未支持自动打开原生终端窗口；请在原生终端中运行 AgentRepo")
}
