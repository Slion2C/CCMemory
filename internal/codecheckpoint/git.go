package codecheckpoint

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
)

const (
	maxGitOutput  = 512 << 20
	maxGitStderr  = 4096
	zeroSHA1      = "0000000000000000000000000000000000000000"
	fixedAuthorTS = "@0 +0000"
)

var (
	gitOnce   sync.Once
	gitBin    string
	gitLookup error

	hooksOnce sync.Once
	hooksDir  string
	hooksErr  error
)

// gitOptions controls one git invocation.
type gitOptions struct {
	// Dir is passed as -C. Empty means the current directory.
	Dir string
	// IndexFile sets GIT_INDEX_FILE, which keeps the index private to the call.
	IndexFile string
	// Env adds KEY=VALUE entries after the sanitized base environment.
	Env   []string
	Stdin io.Reader
	// Redact lists strings, such as a remote URL, that must not appear in errors.
	Redact []string
	// Config adds "key=value" entries as -c arguments. They override the defaults below.
	Config []string
	// UserConfig keeps the user's global git config readable. Combined with
	// InheritTextConfig it also keeps system config/attributes for source capture.
	// Writes must use a private index/object store; hooks and fsmonitor stay disabled.
	UserConfig bool
	// InheritTextConfig omits the core.autocrlf=false override, so the repository's own
	// line-ending config applies. Capture uses it to match git add; restore uses it
	// to detect conversions that the target would cause.
	InheritTextConfig bool
}

// gitError wraps a failed git command. Its message holds the subcommand and a redacted,
// truncated stderr. Unwrap returns the *exec.ExitError, so callers can read the exit code.
type gitError struct {
	op     string
	err    error
	stderr string
}

func (e *gitError) Error() string {
	if e.stderr == "" {
		return fmt.Sprintf("git %s failed: %v", e.op, e.err)
	}
	return fmt.Sprintf("git %s failed: %v: %s", e.op, e.err, e.stderr)
}

func (e *gitError) Unwrap() error { return e.err }

// exitCode returns the git exit code of err, or -1 when err is not an exit error.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func resolveGit() (string, error) {
	gitOnce.Do(func() {
		gitBin, gitLookup = exec.LookPath("git")
	})
	return gitBin, gitLookup
}

// noHooksDir is an empty directory set as core.hooksPath, so no repository hook runs.
func noHooksDir() (string, error) {
	hooksOnce.Do(func() {
		hooksDir, hooksErr = os.MkdirTemp("", "agentrepo-cp-nohooks-")
	})
	return hooksDir, hooksErr
}

// gitCommand builds a git command with the isolation flags applied to every call.
// It isolates configuration by default and disables hooks, background gc and optional
// index locks. Source capture opts into its Git rules with a private index/object store.
func gitCommand(ctx context.Context, opt gitOptions, args ...string) (*exec.Cmd, error) {
	bin, err := resolveGit()
	if err != nil {
		return nil, fmt.Errorf("git executable not found: %w", err)
	}
	hooks, err := noHooksDir()
	if err != nil {
		return nil, err
	}
	full := make([]string, 0, len(args)+20)
	if opt.Dir != "" {
		full = append(full, "-C", opt.Dir)
	}
	full = append(full,
		"-c", "core.hooksPath="+hooks,
		"-c", "core.fsmonitor=false",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-c", "advice.detachedHead=false",
		"-c", "protocol.ext.allow=never",
		"-c", "core.longpaths=true",
	)
	if !opt.InheritTextConfig {
		full = append(full, "-c", "core.autocrlf=false")
	}
	for _, c := range opt.Config {
		full = append(full, "-c", c)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	hideGitCommand(cmd)
	cmd.Env = gitEnv(opt)
	cmd.Stdin = opt.Stdin
	return cmd, nil
}

// gitEnv drops every GIT_* variable from the parent environment so an ambient GIT_DIR or
// GIT_INDEX_FILE cannot point a command at another repository.
func gitEnv(opt gitOptions) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+12)
	for _, kv := range base {
		if strings.HasPrefix(strings.ToUpper(kv), "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	if !opt.UserConfig || !opt.InheritTextConfig {
		env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1")
	}
	if !opt.UserConfig {
		env = append(env, "GIT_CONFIG_GLOBAL="+os.DevNull)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"LC_ALL=C",
	)
	if opt.IndexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+opt.IndexFile)
	}
	return append(env, opt.Env...)
}

// runGit runs one git command and returns its bounded stdout.
func runGit(ctx context.Context, opt gitOptions, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, errors.New("runGit: no subcommand")
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := gitCommand(cctx, opt, args...)
	if err != nil {
		return nil, err
	}
	out := &boundedBuffer{max: maxGitOutput, cancel: cancel}
	stderr := &boundedBuffer{max: maxGitStderr, cancel: func() {}, lenient: true}
	cmd.Stdout = out
	cmd.Stderr = stderr
	runErr := cmd.Run()
	if out.over {
		return nil, fmt.Errorf("git %s output: %w (limit %d bytes)", args[0], ErrTooLarge, maxGitOutput)
	}
	if runErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &gitError{op: args[0], err: runErr, stderr: sanitizeStderr(stderr.buf.String(), opt.Redact)}
	}
	return out.buf.Bytes(), nil
}

func sanitizeStderr(s string, redact []string) string {
	for _, r := range redact {
		if r != "" {
			s = strings.ReplaceAll(s, r, "<remote>")
		}
	}
	return strings.TrimSpace(s)
}

var errOutputLimit = errors.New("output limit reached")

// boundedBuffer stops the child once it writes past max. A lenient buffer discards the
// extra bytes instead, which suits stderr.
type boundedBuffer struct {
	buf     bytes.Buffer
	max     int
	over    bool
	lenient bool
	cancel  context.CancelFunc
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.lenient {
		if room := b.max - b.buf.Len(); room > 0 {
			if len(p) > room {
				b.buf.Write(p[:room])
			} else {
				b.buf.Write(p)
			}
		}
		return len(p), nil
	}
	if b.over {
		return 0, errOutputLimit
	}
	if b.buf.Len()+len(p) > b.max {
		b.over = true
		b.cancel()
		return 0, errOutputLimit
	}
	return b.buf.Write(p)
}

// revParse resolves one revision to a full object id. It returns "" when the revision does
// not exist, so callers can handle an unborn HEAD.
func revParse(ctx context.Context, dir, rev string) (string, error) {
	out, err := runGit(ctx, gitOptions{Dir: dir}, "rev-parse", "--verify", "--quiet", rev)
	if err != nil {
		if exitCode(err) == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// catFileBatch streams the blobs named by ids in order. fn must read the reader to its
// end, or catFileBatch discards the rest. The batch process is stopped on error.
func catFileBatch(ctx context.Context, dir string, ids []string, fn func(i int, r io.Reader, size int64) error) error {
	return catFileBatchWithOptions(ctx, gitOptions{Dir: dir}, ids, fn)
}

func catFileBatchWithOptions(ctx context.Context, opt gitOptions, ids []string, fn func(i int, r io.Reader, size int64) error) error {
	if len(ids) == 0 {
		return nil
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := gitCommand(cctx, opt, "cat-file", "--batch")
	if err != nil {
		return err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr := &boundedBuffer{max: maxGitStderr, cancel: func() {}, lenient: true}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		w := bufio.NewWriter(stdin)
		for _, id := range ids {
			if _, err := w.WriteString(id + "\n"); err != nil {
				break
			}
		}
		_ = w.Flush()
		_ = stdin.Close()
	}()
	br := bufio.NewReaderSize(stdout, 64<<10)
	ferr := func() error {
		for i, id := range ids {
			line, err := br.ReadString('\n')
			if err != nil {
				return fmt.Errorf("cat-file header for %s: %w", id, err)
			}
			fields := strings.Fields(line)
			if len(fields) != 3 || fields[0] != id {
				return fmt.Errorf("cat-file header for %s: unexpected %q", id, strings.TrimSpace(line))
			}
			if fields[1] != "blob" {
				return fmt.Errorf("object %s has type %s, want blob", id, fields[1])
			}
			var size int64
			if _, err := fmt.Sscan(fields[2], &size); err != nil || size < 0 {
				return fmt.Errorf("cat-file size for %s is invalid", id)
			}
			lr := io.LimitReader(br, size)
			if err := fn(i, lr, size); err != nil {
				return err
			}
			if _, err := io.Copy(io.Discard, lr); err != nil {
				return err
			}
			if b, err := br.ReadByte(); err != nil || b != '\n' {
				return fmt.Errorf("cat-file trailer for %s is malformed", id)
			}
		}
		return nil
	}()
	if ferr != nil {
		cancel()
		_ = cmd.Wait()
		return ferr
	}
	if err := cmd.Wait(); err != nil {
		return &gitError{op: "cat-file", err: err, stderr: sanitizeStderr(stderr.buf.String(), nil)}
	}
	return nil
}
