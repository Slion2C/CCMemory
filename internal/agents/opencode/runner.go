package opencode

import (
	"bytes"
	"context"
	"errors"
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

var (
	// ErrOutputLimit reports that an OpenCode CLI invocation exceeded its
	// configured stdout byte cap.
	ErrOutputLimit = errors.New("OpenCode CLI 输出超过上限")
	// ErrUnavailable reports that the OpenCode CLI binary could not be
	// resolved or started.
	ErrUnavailable = errors.New("OpenCode CLI 不可用")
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

// AuthList runs `opencode auth list --format json` against home and returns stdout.
func (r ExecRunner) AuthList(ctx context.Context, home string) (string, error) {
	out, err := r.run(ctx, home, State{}.AuthArgs()...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ImportSession imports an exported inner session payload JSON file into target directory.
func (r ExecRunner) ImportSession(ctx context.Context, home, filePath, directory string) ([]byte, error) {
	return r.run(ctx, home, CLI.DaemonOptOut, "session", "import", filePath, "--directory", directory)
}

// DeleteSession deletes one OpenCode session via `opencode --standalone session delete <id>`.
func (r ExecRunner) DeleteSession(ctx context.Context, home, sessionID string) error {
	if !ValidSessionID(sessionID) {
		return fmt.Errorf("无效的 OpenCode 会话 ID：%q", sessionID)
	}
	_, err := r.run(ctx, home, CLI.DaemonOptOut, "session", "delete", sessionID)
	return err
}

// Run executes an OpenCode CLI subcommand in cwd with bounded stdout, returning
// any captured stdout even when the command fails or times out.
func (r ExecRunner) Run(ctx context.Context, home, cwd string, maxOutput int64, args ...string) ([]byte, error) {
	return r.runWithOptions(ctx, home, cwd, maxOutput, args...)
}

func (r ExecRunner) run(ctx context.Context, home string, cliArgs ...string) ([]byte, error) {
	out, err := r.runWithOptions(ctx, home, "", 0, cliArgs...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r ExecRunner) runWithOptions(ctx context.Context, home, cwd string, maxOutput int64, cliArgs ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	exe, err := command.Resolve(CLI, r.Bin)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrUnavailable, err)
	}
	prog, args, err := command.Program(exe, cliArgs...)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrUnavailable, err)
	}

	environ := os.Environ
	if r.Environ != nil {
		environ = r.Environ
	}
	maxOut := maxOutput
	if maxOut <= 0 {
		maxOut = r.MaxOutput
	}
	if maxOut <= 0 {
		maxOut = defaultMaxOutput
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stdout := &cappedWriter{limit: maxOut, onOverflow: cancel}
	stderr := &cappedWriter{limit: maxStderrBytes}

	cmd := exec.CommandContext(runCtx, prog, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = command.Environment(CLI, home, environ())
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	configureCommand(cmd)

	err = cmd.Run()
	captured := stdout.bytes()
	if stdout.overflowed() {
		return captured, fmt.Errorf("%w：%d 字节", ErrOutputLimit, maxOut)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return captured, ctxErr
	}
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return captured, fmt.Errorf("%w：%v", ErrUnavailable, err)
		}
		if diag := firstDiagnosticLine(stderr.bytes()); diag != "" {
			return captured, fmt.Errorf("OpenCode CLI 执行失败：%w：%s", err, diag)
		}
		return captured, fmt.Errorf("OpenCode CLI 执行失败：%w", err)
	}
	return captured, nil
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
