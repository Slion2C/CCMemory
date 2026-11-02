package agentstate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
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

// ProbeTarget runs the bounded, read-only readiness commands for Claude Code.
func ProbeTarget(ctx context.Context, bin, home string) (Target, error) {
	return ProbeTargetFor(ctx, Agent, bin, home)
}

// ProbeTargetFor runs the two bounded, read-only readiness commands of one
// Agent. It never starts a session, opens a PTY or reads a credential file.
//
// A missing or out-of-range CLI is reported through Target.AgentVersion and
// AuthDetail rather than an error, so PlanRestore can name the blocked
// condition. Only an unreadable version is a hard probe failure.
func ProbeTargetFor(ctx context.Context, agent, bin, home string) (Target, error) {
	target := Target{OS: runtime.GOOS}
	adapter, ok := For(agent)
	if !ok {
		return target, fmt.Errorf("%w：%s", ErrUnsupportedAgent, agent)
	}
	resolvedHome, err := adapter.ResolveHome(home)
	if err != nil {
		return target, err
	}
	target.Home = resolvedHome

	executable, err := terminal.Resolve(agent, bin)
	if err != nil {
		return target, fmt.Errorf("%w：%v", ErrCLIUnavailable, err)
	}
	versionText, err := runProbe(ctx, executable, resolvedHome, adapter.ProbeEnv, adapter.VersionArgs()...)
	if err != nil {
		return target, fmt.Errorf("%w：%v", ErrProbeFailed, err)
	}
	version, ok := adapter.ParseVersion(versionText)
	if !ok {
		return target, fmt.Errorf("%w：无法从 %q 解析版本", ErrProbeFailed, sanitizeProbeText(versionText))
	}
	target.AgentVersion = version.String()
	if !versionInRange(adapter, version) {
		minVersion, maxVersion := adapter.VersionRange()
		target.AuthDetail = fmt.Sprintf("CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s，未检查登录状态",
			version, minVersion, maxVersion)
		return target, nil
	}

	authText, err := runProbe(ctx, executable, resolvedHome, adapter.ProbeEnv, adapter.AuthArgs()...)
	if err != nil {
		target.AuthDetail = fmt.Sprintf("无法读取登录状态：%v", err)
		return target, nil
	}
	status, err := adapter.ParseAuth(authText)
	if err != nil {
		target.AuthDetail = err.Error()
		return target, nil
	}
	target.AuthReady = status.Ready
	target.AuthMethod = status.Method
	target.AuthDetail = status.Detail
	return target, nil
}

// runProbe executes one readiness command. Both stdout and stderr share a
// 512-byte cap so a noisy wrapper cannot fill a pipe or the report.
func runProbe(ctx context.Context, executable, home string, probeEnv func([]string, string) []string, args ...string) (string, error) {
	bin, argv, err := terminal.Program(executable, args...)
	if err != nil {
		return "", err
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, bin, argv...)
	cmd.Stdin = nil
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = probeEnv(os.Environ(), home)
	var out probeWriter
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	text := strings.TrimSpace(out.String())
	if runErr != nil {
		if probeCtx.Err() != nil {
			return text, fmt.Errorf("探测命令 %s 超时", strings.Join(args, " "))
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
