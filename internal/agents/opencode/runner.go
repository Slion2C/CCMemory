package opencode

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"unicode"

	command "agentrepo/internal/agents/command"
)

const (
	defaultMaxOutput int64 = 64 << 20
	maxStderrBytes   int64 = 64 << 10
	maxDiagRunes           = 240
)

// Runner executes one read-only OpenCode CLI request against a native home.
type Runner interface {
	// API performs `opencode api --standalone <METHOD> <path>` and returns stdout.
	API(ctx context.Context, home, method, path string) ([]byte, error)
}

// ExecRunner invokes the resolved opencode CLI via `opencode api --standalone`.
type ExecRunner struct {
	Bin       string
	Environ   func() []string
	MaxOutput int64
}

// API runs a read-only GET request through the OpenCode CLI against home.
func (r ExecRunner) API(ctx context.Context, home, method, path string) ([]byte, error) {
	if method != "GET" {
		return nil, fmt.Errorf("OpenCode CLI 只读通道拒绝非 GET 请求：%q", method)
	}
	return r.run(ctx, home, "api", CLI.DaemonOptOut, method, path)
}

// Version runs `opencode --version` against home and returns stdout.
func (r ExecRunner) Version(ctx context.Context, home string) (string, error) {
	out, err := r.run(ctx, home, State{}.VersionArgs()...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ImportSession imports an exported inner session payload JSON file into target directory.
func (r ExecRunner) ImportSession(ctx context.Context, home, filePath, directory string) ([]byte, error) {
	return r.run(ctx, home, CLI.DaemonOptOut, "session", "import", filePath, "--directory", directory)
}

func (r ExecRunner) run(ctx context.Context, home string, cliArgs ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	exe, err := command.Resolve(CLI, r.Bin)
	if err != nil {
		return nil, err
	}
	prog, args, err := command.Program(exe, cliArgs...)
	if err != nil {
		return nil, err
	}

	environ := os.Environ
	if r.Environ != nil {
		environ = r.Environ
	}
	maxOut := r.MaxOutput
	if maxOut <= 0 {
		maxOut = defaultMaxOutput
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stdout := &cappedWriter{limit: maxOut, onOverflow: cancel}
	stderr := &cappedWriter{limit: maxStderrBytes}

	cmd := exec.CommandContext(runCtx, prog, args...)
	cmd.Env = command.Environment(CLI, home, environ())
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	configureCommand(cmd)

	err = cmd.Run()
	if stdout.overflowed() {
		return nil, fmt.Errorf("OpenCode CLI 输出超过上限 %d 字节", maxOut)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		if diag := firstDiagnosticLine(stderr.bytes()); diag != "" {
			return nil, fmt.Errorf("OpenCode CLI 执行失败：%w：%s", err, diag)
		}
		return nil, fmt.Errorf("OpenCode CLI 执行失败：%w", err)
	}
	return stdout.bytes(), nil
}

type cappedWriter struct {
	limit      int64
	onOverflow func()

	mu       sync.Mutex
	buf      bytes.Buffer
	overflow bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.overflow {
		return len(p), nil
	}
	rem := w.limit - int64(w.buf.Len())
	if rem <= 0 {
		w.overflow = true
		if w.onOverflow != nil {
			w.onOverflow()
		}
		return len(p), nil
	}
	if int64(len(p)) > rem {
		w.buf.Write(p[:rem])
		w.overflow = true
		if w.onOverflow != nil {
			w.onOverflow()
		}
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func (w *cappedWriter) overflowed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.overflow
}

func (w *cappedWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func firstDiagnosticLine(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		cleaned := sanitizeLine(line)
		if cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func sanitizeLine(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := 0
	for _, r := range strings.TrimSpace(s) {
		if r == '\r' || r == '\n' {
			continue
		}
		if unicode.IsControl(r) {
			r = ' '
		}
		b.WriteRune(r)
		runes++
		if runes >= maxDiagRunes {
			b.WriteString("...")
			break
		}
	}
	return strings.TrimSpace(b.String())
}
