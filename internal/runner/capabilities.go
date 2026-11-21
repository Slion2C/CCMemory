package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	command "agentrepo/internal/agents/command"
	devices "agentrepo/internal/devices"
)

// versionTimeout bounds `<bin> --version`. It is a variable so tests can shrink
// it to exercise the deadline path without waiting for the production bound.
var versionTimeout = 5 * time.Second

// Snapshot is the environment and Agent summary sent to the hub. The probe
// that builds it only resolves the configured executables and runs
// `<bin> --version`. It does not open credential files.
type Snapshot struct {
	OS           string
	Arch         string
	Hostname     string
	Capabilities devices.DeviceCapabilities
}

// AgentBin is one Agent's executable descriptor and configured executable.
// app builds this list from the Agent catalogue.
type AgentBin struct {
	CLI command.CLI
	Bin string
}

// Probe reports the OS and the configured Agent executables. A missing Agent
// is an unavailable entry, not a failure.
func Probe(agents []AgentBin) Snapshot {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	capabilities := make([]devices.AgentCapability, 0, len(agents))
	for _, agent := range agents {
		capabilities = append(capabilities, probeAgent(agent.CLI, agent.Bin))
	}
	return Snapshot{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Hostname: host,
		Capabilities: devices.DeviceCapabilities{
			WorkspaceIntegration: true,
			TerminalDemand:       true,
			Agents:               capabilities,
		},
	}
}

func probeAgent(cli command.CLI, bin string) devices.AgentCapability {
	cap := devices.AgentCapability{Name: cli.Name}
	path, err := command.Resolve(cli, bin)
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

// commandVersion runs path --version with the versionTimeout deadline, a closed stdin, and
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

func sanitizeVersion(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if line, _, ok := strings.Cut(raw, "\n"); ok {
		raw = strings.TrimSpace(line)
	}
	var b strings.Builder
	for _, r := range raw {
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
