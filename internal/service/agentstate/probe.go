package agentstate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"agentrepo/internal/service/terminal"
)

// Target describes the machine that would receive a restore. CWD is the
// checkout the operator prepared; it is not discovered by the probe.
type Target struct {
	Home         string
	CWD          string
	OS           string
	AgentVersion string
	AuthReady    bool
	AuthMethod   string
	AuthDetail   string
}

// ProbeTarget runs the two bounded, read-only readiness commands. It never
// starts a session, opens a PTY or reads a credential file.
//
// A missing or out-of-range CLI is reported through Target.AgentVersion and
// AuthDetail rather than an error, so PlanRestore can name the blocked
// condition. Only an unreadable version is a hard probe failure.
func ProbeTarget(ctx context.Context, bin, home string) (Target, error) {
	target := Target{OS: runtime.GOOS}
	if home == "" {
		home = os.Getenv("CLAUDE_CONFIG_DIR")
		if home == "" {
			userHome, err := os.UserHomeDir()
			if err != nil {
				return target, fmt.Errorf("%w：无法确定用户目录：%v", ErrProbeFailed, err)
			}
			home = filepath.Join(userHome, ".claude")
		}
	}
	target.Home = home

	executable, err := terminal.Resolve(Agent, bin)
	if err != nil {
		return target, fmt.Errorf("%w：%v", ErrCLIUnavailable, err)
	}
	versionText, err := runProbe(ctx, executable, home, "--version")
	if err != nil {
		return target, fmt.Errorf("%w：%v", ErrProbeFailed, err)
	}
	version, ok := ParseVersion(versionText)
	if !ok {
		return target, fmt.Errorf("%w：无法从 %q 解析版本", ErrProbeFailed, sanitizeProbeText(versionText))
	}
	target.AgentVersion = version.String()
	if !SupportedVersion(version) {
		target.AuthDetail = fmt.Sprintf("CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s，未检查登录状态",
			version, MinCLIVersion, MaxCLIVersion)
		return target, nil
	}

	authText, err := runProbe(ctx, executable, home, "auth", "status")
	if err != nil {
		target.AuthDetail = fmt.Sprintf("无法读取登录状态：%v", err)
		return target, nil
	}
	var status struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if err := json.Unmarshal([]byte(authText), &status); err != nil {
		target.AuthDetail = "登录状态输出不是合法 JSON"
		return target, nil
	}
	switch {
	case status.LoggedIn == nil:
		target.AuthDetail = "登录状态缺少 loggedIn 字段"
	case !*status.LoggedIn:
		target.AuthDetail = "Claude Code 未登录，请先运行 claude auth login"
	default:
		target.AuthReady = true
		target.AuthMethod = status.AuthMethod
	}
	return target, nil
}

// runProbe executes one readiness command. Both stdout and stderr share a
// 512-byte cap so a noisy wrapper cannot fill a pipe or the report.
func runProbe(ctx context.Context, executable, home string, args ...string) (string, error) {
	bin, argv, err := terminal.Program(executable, args...)
	if err != nil {
		return "", err
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, bin, argv...)
	cmd.Stdin = nil
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = withClaudeConfigDir(os.Environ(), home)
	var out probeWriter
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	text := strings.TrimSpace(out.String())
	if runErr != nil {
		if probeCtx.Err() != nil {
			return text, fmt.Errorf("claude %s 超时", strings.Join(args, " "))
		}
		return text, runErr
	}
	return text, nil
}

func withClaudeConfigDir(base []string, home string) []string {
	const key = "CLAUDE_CONFIG_DIR"
	out := make([]string, 0, len(base)+1)
	for _, value := range base {
		name, _, _ := strings.Cut(value, "=")
		if strings.EqualFold(name, key) {
			continue
		}
		out = append(out, value)
	}
	return append(out, key+"="+home)
}

func sanitizeProbeText(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r == '\t' || r >= 32 {
			b.WriteRune(r)
		}
	}
	text := b.String()
	if utf8.RuneCountInString(text) > 120 {
		text = string([]rune(text)[:120])
	}
	return text
}

// probeWriter keeps the first maxProbeBytes and silently discards the rest.
type probeWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *probeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() < maxProbeBytes {
		room := min(maxProbeBytes-w.buf.Len(), len(p))
		_, _ = w.buf.Write(p[:room])
	}
	return len(p), nil
}

func (w *probeWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
