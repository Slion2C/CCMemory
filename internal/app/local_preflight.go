package app

import (
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/terminal"
)

// localSessionPreflight observes the native writer lock without retaining or
// deleting it. It is not an acquisition guarantee; the native client still owns
// the final resume/acquisition decision after this point-in-time check.
func localSessionPreflight(probe func(string) (bool, error)) func(terminal.Spec) error {
	if probe == nil {
		probe = codex.WriterHold
	}
	return func(spec terminal.Spec) error {
		if spec.SessionID == "" || spec.Agent != codex.CodexAgent {
			return nil
		}
		if spec.Home == "" {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: "无法判断会话占用状态：缺少 Codex 原生目录"}
		}
		home, err := filepath.EvalSymlinks(spec.Home)
		if err == nil {
			var info os.FileInfo
			info, err = os.Stat(home)
			if err == nil && !info.IsDir() {
				err = fmt.Errorf("Codex 原生目录不是目录")
			}
		}
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("无法检查 Codex 原生目录，启动已取消：%v", err)}
		}
		held, err := probe(codex.WriterLockPath(home, spec.SessionID))
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("无法检查会话占用状态，启动已取消：%v", err)}
		}
		if held {
			return &terminal.LaunchError{Reason: "native_busy", Message: "会话已在另一个 Codex 客户端打开，请先关闭那个窗口再重试"}
		}
		return nil
	}
}
