//go:build windows

package hubctl

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// terminatePortOwner kills only an AgentRepo process that is listening on the
// port. The image-name check prevents a recycled port from killing an unrelated
// local service.
func terminatePortOwner(ctx context.Context, port int) error {
	out, err := exec.CommandContext(ctx, "netstat", "-ano", "-p", "tcp").Output()
	if err != nil {
		return fmt.Errorf("无法读取端口监听进程：%w", err)
	}
	suffix := ":" + strconv.Itoa(port)
	pid := ""
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || !strings.HasSuffix(fields[1], suffix) {
			continue
		}
		if !strings.EqualFold(fields[3], "LISTENING") {
			continue
		}
		if _, err := strconv.Atoi(fields[4]); err == nil {
			pid = fields[4]
			break
		}
	}
	if pid == "" {
		return errors.New("没有找到监听该端口的进程")
	}
	tasks, err := exec.CommandContext(ctx, "tasklist", "/FI", "PID eq "+pid, "/FO", "CSV", "/NH").Output()
	if err != nil {
		return fmt.Errorf("无法确认目标进程：%w", err)
	}
	if !strings.Contains(strings.ToLower(string(tasks)), "agentrepo.exe") {
		return fmt.Errorf("端口 %d 被非 AgentRepo 进程占用，拒绝关闭", port)
	}
	if err := exec.CommandContext(ctx, "taskkill", "/PID", pid, "/T", "/F").Run(); err != nil {
		return fmt.Errorf("关闭进程 %s 失败：%w", pid, err)
	}
	return nil
}
