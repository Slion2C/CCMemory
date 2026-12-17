package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/devices"
	"agentrepo/internal/platform/safefs"
)

func (c *Client) handleWorkspaceDelete(req devices.WorkspaceDelete) devices.WorkspaceDelete {
	res := req
	res.Removed = false
	res.Error = ""
	path := strings.TrimSpace(req.Path)
	if path == "" {
		res.Error = "缺少工作区路径"
		return res
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		res.Error = "工作区路径必须是绝对路径"
		return res
	}
	if reason := unsafeWorkspaceDelete(clean, c.DataDir); reason != "" {
		res.Error = reason
		return res
	}
	if err := os.RemoveAll(clean); err != nil {
		res.Error = fmt.Sprintf("删除工作区失败：%v", err)
		return res
	}
	res.Removed = true
	return res
}

// unsafeWorkspaceDelete refuses the roots whose loss would take the machine or
// the Runner with it. A registered managed workspace below the data directory
// is explicitly allowed.
func unsafeWorkspaceDelete(path, dataDir string) string {
	volume := filepath.VolumeName(path)
	if path == volume || path == volume+string(filepath.Separator) {
		return "拒绝删除卷根目录"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = filepath.Clean(home)
		if path == home || safefs.WithinOrEqual(path, home) {
			return "拒绝删除用户主目录或它的上级目录"
		}
	}
	if dataDir != "" {
		dataDir = filepath.Clean(dataDir)
		if path == dataDir || safefs.WithinOrEqual(path, dataDir) {
			return "拒绝删除 Runner 数据目录或它的上级目录"
		}
	}
	return ""
}
