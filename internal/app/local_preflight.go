package app

import (
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/terminal"
)

// localSessionPreflight observes the native writer lock without retaining or
// deleting it. It is not an acquisition guarantee; the native client still owns
// the final resume/acquisition decision after this point-in-time check.
func localSessionPreflight(catalog *agentcatalog.Catalog, probe func(string) (bool, error)) func(terminal.Spec) error {
	if catalog == nil {
		catalog = agentcatalog.Default()
	}
	return func(spec terminal.Spec) error {
		if spec.SessionID == "" || catalog.WriterLockPath(spec.Agent, "x", spec.SessionID) == "" {
			return nil
		}
		display := catalog.Display(spec.Agent)
		if spec.Home == "" {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("无法判断会话占用状态：缺少 %s 原生目录", display)}
		}
		home, err := filepath.EvalSymlinks(spec.Home)
		if err == nil {
			var info os.FileInfo
			info, err = os.Stat(home)
			if err == nil && !info.IsDir() {
				err = fmt.Errorf("%s 原生目录不是目录", display)
			}
		}
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("无法检查 %s 原生目录，启动已取消：%v", display, err)}
		}
		lockPath := catalog.WriterLockPath(spec.Agent, home, spec.SessionID)
		if lockPath == "" {
			return nil
		}
		var held bool
		if probe != nil {
			held, err = probe(lockPath)
		} else {
			held, err = catalog.WriterHeld(spec.Agent, lockPath)
		}
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("无法检查会话占用状态，启动已取消：%v", err)}
		}
		if held {
			return &terminal.LaunchError{Reason: "native_busy", Message: fmt.Sprintf("会话已在另一个 %s 客户端打开，请先关闭那个窗口再重试", display)}
		}
		return nil
	}
}
