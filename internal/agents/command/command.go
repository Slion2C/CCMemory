package command

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// HomeVar is one environment variable derived from a native home. Its value is
// filepath.Join(home, Rel); an empty Rel means the home itself.
type HomeVar struct {
	Name string `json:"name"`
	Rel  string `json:"rel,omitempty"`
}

// DefaultHome describes where the CLI looks when none of HomeVars is set:
// $Env (or <user home>/<Fallback> when Env is unset or empty) joined with Sub.
type DefaultHome struct {
	Env      string `json:"env,omitempty"`
	Fallback string `json:"fallback"`
	Sub      string `json:"sub,omitempty"`
}

// CLI is the launch-time knowledge of one Agent executable. Each Agent package
// exports its own value; this package holds no list of Agents.
type CLI struct {
	// Name is the PATH lookup name, the Agent identifier and the stem of the
	// legacy --<name>-bin flag.
	Name string `json:"name"`
	// HomeVars names environment variables derived from a native home.
	HomeVars []HomeVar `json:"homeVars,omitempty"`
	// Unset names variables removed whenever HomeVars are applied.
	Unset []string `json:"unset,omitempty"`
	// SkipDefault, when set, leaves the environment untouched for a home equal
	// to the CLI's own default, so the user's real configuration keeps working.
	SkipDefault *DefaultHome `json:"skipDefault,omitempty"`
	// Entries are npm global-layout entry points, relative to a shim's
	// directory, used when a wrapper's contents cannot be understood.
	Entries []string `json:"entries,omitempty"`
	// DaemonOptOut is a flag prepended to a terminal launch when the CLI's
	// --help lists it, keeping the TUI inside the supervised process tree.
	DaemonOptOut string `json:"daemonOptOut,omitempty"`
	// Hooks names the launch-scoped hook injection the terminal worker uses.
	// Empty means the CLI has no process-scoped hook configuration.
	Hooks string `json:"hooks,omitempty"`
}

// UnmarshalJSON accepts both the current HomeVars shape and legacy launch
// records written with homeEnv/homeParent.
func (c *CLI) UnmarshalJSON(data []byte) error {
	type cliAlias CLI
	var aux struct {
		cliAlias
		HomeEnv    string `json:"homeEnv,omitempty"`
		HomeParent bool   `json:"homeParent,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*c = CLI(aux.cliAlias)
	if len(c.HomeVars) == 0 && aux.HomeEnv != "" {
		hv := HomeVar{Name: aux.HomeEnv}
		if aux.HomeParent {
			hv.Rel = ".."
		}
		c.HomeVars = []HomeVar{hv}
	}
	return nil
}

// HookSettingsJSON injects hooks as a JSON string passed with --settings.
const HookSettingsJSON = "settings-json"

// Resolve finds the real entry point for an Agent CLI. empty override means
// "look on PATH"; a non-empty override is --<agent>-bin or --agent-bin.
//
// On Windows, PATH hits npm's .cmd / .ps1 shims, which cannot carry a PTY.
// Looking only at exec.LookPath would pass unit tests and fail against a real
// Codex install, so wrapper contents and the standard vendor layout are both
// consulted.
func Resolve(cli CLI, override string) (string, error) {
	agent := cli.Name
	if agent == "" {
		return "", fmt.Errorf("缺少 Agent 名称")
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
		return realEntry(cli, absolute)
	}
	found, err := exec.LookPath(agent)
	if err != nil {
		return "", fmt.Errorf("未找到 %s；请先安装并加入 PATH，或用 --%s-bin 指定可执行文件", agent, agent)
	}
	return realEntry(cli, found)
}

var nodeModulesEntry = regexp.MustCompile(`node_modules[\\/][^"'\s)]+`)

// realEntry turns a PATH hit or an override into something a PTY can start.
func realEntry(cli CLI, path string) (string, error) {
	agent := cli.Name
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".cmd", ".bat", ".ps1":
		entry, err := wrapperEntry(cli, path)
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
func wrapperEntry(cli CLI, wrapper string) (string, error) {
	agent := cli.Name
	dir := filepath.Dir(wrapper)
	if data, err := os.ReadFile(wrapper); err == nil {
		for _, match := range nodeModulesEntry.FindAllString(string(data), -1) {
			candidate := filepath.Join(dir, filepath.FromSlash(match))
			if supportedEntry(candidate) {
				return candidate, nil
			}
		}
	}
	for _, rel := range cli.Entries {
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
	return "", fmt.Errorf("已找到 JavaScript 入口 %s，但未找到 Node.js 运行时；请安装 Node.js 或改用 --agent-bin 指定可执行文件", filepath.Base(entry))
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

// Environment returns base with the Agent's native home variables applied and
// any Unset variables removed. When SkipDefault is set and home equals the
// CLI's default home resolved from base, base is returned unchanged.
func Environment(cli CLI, home string, base []string) []string {
	if home == "" || len(cli.HomeVars) == 0 {
		return base
	}
	if cli.SkipDefault != nil {
		if def, ok := resolveDefaultHome(cli.SkipDefault, base); ok && sameCleanPath(home, def) {
			return base
		}
	}
	drop := make([]string, 0, len(cli.HomeVars)+len(cli.Unset))
	for _, hv := range cli.HomeVars {
		if hv.Name != "" {
			drop = append(drop, hv.Name)
		}
	}
	drop = append(drop, cli.Unset...)
	out := make([]string, 0, len(base)+len(cli.HomeVars))
	for _, value := range base {
		key := value
		if index := strings.IndexByte(value, '='); index >= 0 {
			key = value[:index]
		}
		if matchesAnyFold(key, drop) {
			continue
		}
		out = append(out, value)
	}
	for _, hv := range cli.HomeVars {
		if hv.Name == "" {
			continue
		}
		val := home
		if hv.Rel != "" {
			val = filepath.Join(home, filepath.FromSlash(hv.Rel))
		}
		out = append(out, hv.Name+"="+val)
	}
	return out
}

func resolveDefaultHome(def *DefaultHome, base []string) (string, bool) {
	if def == nil {
		return "", false
	}
	root := lookupEnv(base, def.Env)
	if root == "" {
		if def.Fallback == "" && def.Sub == "" {
			return "", false
		}
		userHome, err := os.UserHomeDir()
		if err != nil || userHome == "" {
			return "", false
		}
		root = userHome
		if def.Fallback != "" {
			root = filepath.Join(userHome, filepath.FromSlash(def.Fallback))
		}
	}
	if def.Sub != "" {
		root = filepath.Join(root, filepath.FromSlash(def.Sub))
	}
	return filepath.Clean(root), true
}

func lookupEnv(base []string, name string) string {
	if name == "" {
		return ""
	}
	val := ""
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		match := k == name
		if runtime.GOOS == "windows" {
			match = strings.EqualFold(k, name)
		}
		if match {
			val = v
		}
	}
	return val
}

func sameCleanPath(a, b string) bool {
	ca := filepath.Clean(filepath.FromSlash(a))
	cb := filepath.Clean(filepath.FromSlash(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func matchesAnyFold(key string, names []string) bool {
	for _, name := range names {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}
