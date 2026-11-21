package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	command "agentrepo/internal/agents/command"
	terminal "agentrepo/internal/terminal"
)

// Command builds the native Agent command for one spec: native cwd, native
// home, resume arguments only. It adds no flag that could bypass login,
// approval or sandbox.
func Command(spec terminal.Spec) (*exec.Cmd, error) {
	if spec.Agent == "" || spec.CLI.Name != spec.Agent {
		return nil, terminal.Launchf("不支持的 Agent：%s（启动登记缺少匹配的 Agent 描述）", spec.Agent)
	}
	cwd, err := terminal.PrepareCWD(spec.CWD)
	if err != nil {
		return nil, terminal.Launchf("%s", err)
	}
	spec.CWD = cwd
	if spec.Executable == "" {
		return nil, terminal.Launchf("终端启动登记缺少可执行文件")
	}
	st, err := os.Stat(spec.Executable)
	if err != nil || st.IsDir() {
		return nil, terminal.Launchf("Agent 可执行文件不存在：%s（请重新安装或用 --%s-bin 指定）", spec.Executable, spec.Agent)
	}

	ext := strings.ToLower(filepath.Ext(spec.Executable))
	if ext == ".cmd" || ext == ".bat" || ext == ".ps1" {
		return nil, terminal.Launchf("%s 是 shell 包装器，不能承载 PTY；请指定真实可执行文件（或 .js 入口）", spec.Executable)
	}
	bin, argv, err := command.Program(spec.Executable, spec.Args...)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, argv...)
	cmd.Dir = spec.CWD
	// spec.Env is the launch-scoped Agent environment (for example a proxy);
	// the native home variable is still forced below so it can never be
	// duplicated or overridden by a stale value.
	cmd.Env = command.Environment(spec.CLI, spec.Home, terminal.MergeAgentEnv(os.Environ(), spec.Env))
	return cmd, nil
}
