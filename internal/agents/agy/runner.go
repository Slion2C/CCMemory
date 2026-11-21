package agy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	command "agentrepo/internal/agents/command"
)

const (
	defaultMaxOutput int64 = 64 << 20
	maxStderrBytes   int64 = 64 << 10
	maxDiagRunes           = 240
)

var (
	// ErrOutputLimit reports that an agy CLI invocation exceeded its stdout cap.
	ErrOutputLimit = errors.New("Antigravity CLI 输出超过上限")
	// ErrUnavailable reports that the agy CLI binary could not be resolved or started.
	ErrUnavailable = errors.New("Antigravity CLI 不可用")
)

// Runner executes bounded agy CLI commands.
type Runner interface {
	Version(ctx context.Context, home string) (string, error)
	Models(ctx context.Context, home string) (string, error)
}

// ExecRunner invokes the resolved agy binary.
type ExecRunner struct {
	Bin       string
	Environ   func() []string
	MaxOutput int64
}

// Version runs `agy --version` and returns stdout.
func (r ExecRunner) Version(ctx context.Context, home string) (string, error) {
	out, err := r.Run(ctx, home, "", 0, nil, State{}.VersionArgs()...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Models runs `agy models` and returns stdout.
func (r ExecRunner) Models(ctx context.Context, home string) (string, error) {
	out, err := r.Run(ctx, home, "", 0, nil, State{}.AuthArgs()...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Run executes `agy` in cwd with optional stdin and isolated home override.
// When home differs from the default user home and ends in `.gemini/antigravity-cli`,
// USERPROFILE and HOME are pointed at its user-home root so agy isolates its
// state without touching the user's real directory (used for summary cuts and tests).
func (r ExecRunner) Run(ctx context.Context, home, cwd string, maxOutput int64, stdin []byte, cliArgs ...string) ([]byte, error) {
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

	cmd := exec.CommandContext(ctx, prog, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = ProbeEnvForHome(environ(), home)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.WaitDelay = 5 * time.Second

	stdout := &boundedBuffer{limit: maxOut}
	stderr := &boundedBuffer{limit: maxStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err = cmd.Run()
	if ctx.Err() != nil {
		return stdout.Bytes(), ctx.Err()
	}
	if stdout.truncated {
		return stdout.Bytes(), ErrOutputLimit
	}
	if err != nil {
		diag := sanitizeDiag(stderr.String())
		if diag == "" {
			diag = sanitizeDiag(stdout.String())
		}
		if diag != "" {
			return stdout.Bytes(), fmt.Errorf("agy %s 失败（%w）：%s", strings.Join(cliArgs, " "), err, diag)
		}
		return stdout.Bytes(), fmt.Errorf("agy %s 失败：%w", strings.Join(cliArgs, " "), err)
	}
	return stdout.Bytes(), nil
}

// ProbeEnvForHome returns base unchanged when home is empty or matches the
// user's default antigravity-cli home. Otherwise, if home ends in
// `.gemini/antigravity-cli`, it sets USERPROFILE and HOME to the parent of
// `.gemini` so isolated summary/test runs never touch the real home.
func ProbeEnvForHome(base []string, home string) []string {
	if home == "" {
		return base
	}
	def, err := (State{}).ResolveHome("")
	if err == nil && sameCleanPath(home, def) {
		return base
	}
	clean := filepath.Clean(home)
	if filepath.Base(clean) == appDataDirCLI && filepath.Base(filepath.Dir(clean)) == ".gemini" {
		userRoot := filepath.Dir(filepath.Dir(clean))
		return setHomeEnv(base, userRoot)
	}
	return base
}

func setHomeEnv(base []string, userRoot string) []string {
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, "HOME") || strings.EqualFold(k, "USERPROFILE")) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "HOME="+userRoot, "USERPROFILE="+userRoot)
	return out
}

func sameCleanPath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// RemoveDirWithRetry removes an isolated temporary directory, tolerating brief
// file locks held by agy's exiting background updater on Windows.
func RemoveDirWithRetry(dir string) error {
	if dir == "" {
		return nil
	}
	var err error
	for i := range 6 {
		err = os.RemoveAll(dir)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		time.Sleep(time.Duration(100*(i+1)) * time.Millisecond)
	}
	return err
}

type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	remaining := b.limit - int64(b.buf.Len())
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if int64(len(p)) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func sanitizeDiag(raw string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r == '\r' || r == '\n' || r == '\t' {
			r = ' '
		} else if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= maxDiagRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}
