package command

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Resolve finds the real entry point for an Agent CLI. empty override means
// "look on PATH"; a non-empty override is --codex-bin / --claude-bin.
//
// On Windows, PATH hits npm's .cmd / .ps1 shims, which cannot carry a PTY.
// Looking only at exec.LookPath would pass unit tests and fail against a real
// Codex install, so wrapper contents and the standard vendor layout are both
// consulted.
func Resolve(agent, override string) (string, error) {
	if agent != "codex" && agent != "claude" {
		return "", fmt.Errorf("不支持的 Agent：%s", agent)
	}
	if override != "" {
		absolute, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("无法解析 --%s-bin 指定的路径：%v", agent, err)
		}
		st, err := os.Stat(absolute)
		if err != nil || st.IsDir() {
			return "", fmt.Errorf("--%s-bin 指定的可执行文件不存在：%s", agent, override)
		}
		return realEntry(agent, absolute)
	}
	found, err := exec.LookPath(agent)
	if err != nil {
		return "", fmt.Errorf("未找到 %s；请先安装并加入 PATH，或用 --%s-bin 指定可执行文件", agent, agent)
	}
	return realEntry(agent, found)
}

var nodeModulesEntry = regexp.MustCompile(`node_modules[\\/][^"'\s)]+`)

// knownEntries is the standard npm global layout, used when a wrapper's
// contents cannot be understood. Keep in sync with the wrapper scan above.
var knownEntries = map[string][]string{
	"codex":  {"node_modules/@openai/codex/bin/codex.js"},
	"claude": {"node_modules/@anthropic-ai/claude-code/bin/claude.exe"},
}

// realEntry turns a PATH hit or an override into something a PTY can start.
func realEntry(agent, path string) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".cmd", ".bat", ".ps1":
		entry, err := wrapperEntry(agent, path)
		if err != nil {
			return "", err
		}
		path = entry
		ext = strings.ToLower(filepath.Ext(path))
	case "":
		if runtime.GOOS == "windows" {
			return "", fmt.Errorf("%s 是 shell 包装器，不能直接作为终端入口；请用 --%s-bin 指定真实可执行文件", agent, agent)
		}
	}
	if ext == ".js" || ext == ".cjs" || ext == ".mjs" {
		if _, err := nodeRuntime(path); err != nil {
			return "", err
		}
	}
	return path, nil
}

// wrapperEntry reads an npm shim and resolves the package entry it references.
// Falling back to the known vendor layout keeps hand-written shims working.
func wrapperEntry(agent, wrapper string) (string, error) {
	dir := filepath.Dir(wrapper)
	if data, err := os.ReadFile(wrapper); err == nil {
		for _, match := range nodeModulesEntry.FindAllString(string(data), -1) {
			candidate := filepath.Join(dir, filepath.FromSlash(match))
			if supportedEntry(candidate) {
				return candidate, nil
			}
		}
	}
	for _, rel := range knownEntries[agent] {
		candidate := filepath.Join(dir, filepath.FromSlash(rel))
		if supportedEntry(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s 通过 shell 包装器启动，未找到可直接执行的入口；请用 --%s-bin 指定真实可执行文件或 .js 入口", agent, agent)
}

func supportedEntry(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".exe", ".com", ".js", ".cjs", ".mjs":
		return true
	}
	return false
}

// nodeRuntime finds Node.js for a .js entry: first beside the npm prefix, then
// on PATH. The worker must never accept a .js entry without a runtime.
func nodeRuntime(entry string) (string, error) {
	for dir := filepath.Dir(entry); ; {
		for _, name := range []string{"node.exe", "node"} {
			candidate := filepath.Join(dir, name)
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() && st.Mode().IsRegular() {
				return candidate, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if node, err := exec.LookPath("node"); err == nil {
		return node, nil
	}
	return "", fmt.Errorf("已找到 JavaScript 入口 %s，但未找到 Node.js 运行时；请安装 Node.js 或改用 --codex-bin/--claude-bin 指定可执行文件", filepath.Base(entry))
}

// Program is the command line used to start an agent entry. JavaScript
// entries run under the Node.js binary nodeRuntime finds, which is the same
// rule a terminal launch uses. The returned args do not include argv[0].
func Program(executable string, args ...string) (string, []string, error) {
	switch strings.ToLower(filepath.Ext(executable)) {
	case ".js", ".cjs", ".mjs":
		node, err := nodeRuntime(executable)
		if err != nil {
			return "", nil, err
		}
		return node, append([]string{executable}, args...), nil
	default:
		return executable, append([]string{}, args...), nil
	}
}

// environment replaces (never duplicates) the Agent's native home variable.
func Environment(agent, home string, base []string) []string {
	if home == "" {
		return base
	}
	name := "CODEX_HOME"
	if agent == "claude" {
		name = "CLAUDE_CONFIG_DIR"
	}
	out := make([]string, 0, len(base)+1)
	for _, value := range base {
		key := value
		if index := strings.IndexByte(value, '='); index >= 0 {
			key = value[:index]
		}
		if strings.EqualFold(key, name) {
			continue
		}
		out = append(out, value)
	}
	return append(out, name+"="+home)
}
