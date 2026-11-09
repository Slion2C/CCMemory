package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	command "agentrepo/internal/agents/command"
	devices "agentrepo/internal/devices"
)

const versionTimeout = 3 * time.Second

// Snapshot is the environment and Agent summary sent to the hub. The probe
// that builds it only resolves the configured executables and runs
// `<bin> --version`. It does not open credential files.
type Snapshot struct {
	OS           string
	Arch         string
	Hostname     string
	Capabilities devices.DeviceCapabilities
}

// Probe reports the OS and the codex/claude executables. A missing Agent is
// an unavailable entry, not a failure.
func Probe(codexBin, claudeBin string) Snapshot {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return Snapshot{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Hostname: host,
		Capabilities: devices.DeviceCapabilities{WorkspaceIntegration: true, TerminalDemand: true, Agents: []devices.AgentCapability{
			probeAgent("codex", codexBin),
			probeAgent("claude", claudeBin),
		}},
	}
}

func probeAgent(name, bin string) devices.AgentCapability {
	cap := devices.AgentCapability{Name: name}
	path, err := command.Resolve(name, bin)
	if err != nil {
		return cap
	}
	cap.Path = path
	version := commandVersion(path)
	if version == "" {
		return cap
	}
	cap.Version = version
	cap.Available = true
	return cap
}

// commandVersion runs path --version with a 3s deadline, a closed stdin, and
// at most 512 bytes of combined output.
func commandVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()
	bin, argv, err := command.Program(path, "--version")
	if err != nil {
		return ""
	}
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Stdin = nil
	cmd.WaitDelay = 500 * time.Millisecond
	var out cappedWriter
	cmd.Stdout = &out
	cmd.Stderr = &out
	_ = cmd.Run()
	return sanitizeVersion(out.String())
}

// sanitizeVersion reduces probe output to one version line. Agents wrap their
// CLI, so stdout and stderr are merged and a wrapper may print a diagnostic
// first: the npm Codex entry prints "WARNING: failed to clean up stale arg0
// temp dirs" before the real "codex-cli 0.167.0" line, and taking the first
// line reported that warning as the Agent version.
func sanitizeVersion(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	chosen := ""
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || probeNoise(line) {
			continue
		}
		if versionToken.MatchString(line) {
			chosen = line
			break
		}
		if chosen == "" {
			chosen = line
		}
	}
	var b strings.Builder
	for _, r := range chosen {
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

// versionToken matches the "1.2" / "1.2.3" shape every Agent CLI prints.
var versionToken = regexp.MustCompile(`\d+\.\d+`)

// probeNoise reports diagnostics that a wrapper writes to stderr next to the
// version, so they are never mistaken for it.
func probeNoise(line string) bool {
	lower := strings.ToLower(line)
	for _, prefix := range []string{"warning:", "warn:", "error:", "错误", "警告", "traceback"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// cappedWriter keeps the first 512 bytes and discards the rest so a noisy
// version command cannot fill a pipe or the report.
type cappedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() < 512 {
		room := 512 - w.buf.Len()
		if len(p) < room {
			room = len(p)
		}
		_, _ = w.buf.Write(p[:room])
	}
	return len(p), nil
}

func (w *cappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
