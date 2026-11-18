//go:build !windows

package hubctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func terminatePortOwner(ctx context.Context, port int) error {
	out, err := exec.CommandContext(ctx, "lsof", "-t", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN").Output()
	if err != nil {
		return fmt.Errorf("无法读取端口监听进程（需要 lsof）：%w", err)
	}
	for _, raw := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil || !strings.Contains(strings.ReplaceAll(string(cmdline), "\x00", " "), "agentrepo") {
			continue
		}
		process, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if err := process.Kill(); err != nil {
			return fmt.Errorf("关闭进程 %d 失败：%w", pid, err)
		}
		return nil
	}
	return errors.New("没有找到可关闭的 AgentRepo 进程")
}
