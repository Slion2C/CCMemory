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

	command "agentrepo/internal/agents/command"
)

// Target describes the machine that would receive a restore. CWD is the
// checkout the operator prepared; it is not discovered by the probe.
type Target struct {
	// ReplaceExisting is used only for a stopped, session-bound native home.
	// Plans pin existing file digests and Apply refuses changes made afterward.
	ReplaceExisting bool
	Home            string
	CWD             string
	OS              string
	AgentVersion    string
	AuthReady       bool
	AuthMethod      string
	AuthDetail      string
}

// ProbeTargetFor runs the two bounded, read-only readiness commands of one
// Agent. It never starts a session, opens a PTY or reads a credential file.
//
// A missing or out-of-range CLI is reported through Target.AgentVersion and
// AuthDetail rather than an error, so PlanRestore can name the blocked
// condition. Only an unreadable version is a hard probe failure.
func (e *Engine) ProbeTargetFor(ctx context.Context, agent, bin, home string) (Target, error) {
	target := Target{OS: runtime.GOOS}
	adapter, ok := e.For(agent)
	if !ok {
		return target, fmt.Errorf("%w：%s", ErrUnsupportedAgent, agent)
	}
	resolvedHome, err := adapter.ResolveHome(home)
	if err != nil {
		return target, err
	}
	target.Home = resolvedHome

	executable, err := command.Resolve(adapter.CLI(), bin)
	if err != nil {
		return target, fmt.Errorf("%w：%v", ErrCLIUnavailable, err)
	}
	versionTimeout, authTimeout := probeTimeouts(adapter)
	versionText, err := runProbe(ctx, versionTimeout, executable, resolvedHome, adapter.ProbeEnv, adapter.VersionArgs()...)
	if err != nil {
		return target, fmt.Errorf("%w：%v", ErrProbeFailed, err)
	}
	version, ok := adapter.ParseVersion(versionText)
	if !ok {
		return target, fmt.Errorf("%w：无法从 %q 解析版本", ErrProbeFailed, SanitizeProbeText(versionText))
	}
	target.AgentVersion = version.String()
	if !VersionInRange(adapter, version) {
		minVersion, maxVersion := adapter.VersionRange()
		target.AuthDetail = fmt.Sprintf("CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s，未检查登录状态",
			version, minVersion, maxVersion)
		return target, nil
	}

	authText, err := runProbe(ctx, authTimeout, executable, resolvedHome, adapter.ProbeEnv, adapter.AuthArgs()...)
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
// bounded cap so a noisy wrapper cannot fill a pipe or the report. Auth JSON
// may contain long native home paths and must not be silently truncated.
// probeTimeouts returns the readiness deadlines for one adapter, falling back
// to the default bound when it declares none.
func probeTimeouts(adapter Adapter) (version, auth time.Duration) {
	version, auth = probeTimeout, probeTimeout
	if custom, ok := adapter.(VersionProbeTimer); ok {
		if d := custom.VersionProbeTimeout(); d > 0 {
			version = d
		}
	}
	if custom, ok := adapter.(AuthProbeTimer); ok {
		if d := custom.AuthProbeTimeout(); d > 0 {
			auth = d
		}
	}
	return version, auth
}

func runProbe(ctx context.Context, timeout time.Duration, executable, home string, probeEnv func([]string, string) []string, args ...string) (string, error) {
	bin, argv, err := command.Program(executable, args...)
	if err != nil {
		return "", err
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, bin, argv...)
	cmd.Stdin = nil
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = probeEnv(os.Environ(), home)
	var out probeWriter
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	if out.truncated {
		return "", fmt.Errorf("探测命令输出超过 %d 字节", maxProbeBytes)
	}
	text := strings.TrimSpace(out.String())
	if runErr != nil {
		if probeCtx.Err() != nil {
			return text, fmt.Errorf("探测命令 %s 超时", strings.Join(args, " "))
		}
		return text, runErr
	}
	return text, nil
}

func SanitizeProbeText(raw string) string {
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
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

func (w *probeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) > maxProbeBytes-w.buf.Len() {
		w.truncated = true
	}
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
