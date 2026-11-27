package gitworktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// readTimeout bounds one read-only Git process.
	readTimeout = 15 * time.Second
	// writeTimeout bounds one worktree mutation, which may copy many files.
	writeTimeout = 30 * time.Second
	// longPathsOption keeps Windows paths beyond MAX_PATH working without
	// rewriting the user's global configuration.
	longPathsOption = "core.longpaths=true"
	// diagnosticLimit caps the Git stderr text copied into an error message.
	diagnosticLimit = 300
)

// repository runs one Git command in a fixed directory.
type repository struct{ dir string }

// gitError names the Git subcommand and the first stderr line. The full stderr
// stays out of the message so a repository-defined message cannot flood the UI.
type gitError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitError) Error() string {
	name := subcommand(e.args)
	if text := diagnostic(e.stderr); text != "" {
		return fmt.Sprintf("git %s 失败：%s", name, text)
	}
	return fmt.Sprintf("git %s 失败：%v", name, e.err)
}

func (e *gitError) Unwrap() error { return e.err }

// progressOnly reports whether a Git stderr line is progress output rather than
// a diagnosis. Such a line must never become the error message.
func progressOnly(text string) bool {
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{
		"receiving objects:", "resolving deltas:", "updating files:",
		"preparing worktree", "checking out", "remote: counting objects",
		"remote: compressing objects", "remote: total",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return trimmed == ""
}

// truncate bounds one diagnostic line so a repository-defined message cannot
// flood the UI.
func truncate(line string) string {
	runes := []rune(line)
	if len(runes) > diagnosticLimit {
		return string(runes[:diagnosticLimit]) + "…"
	}
	return line
}

// diagnostic returns the most useful stderr line: the first fatal/error line,
// otherwise the first line that is not progress output.
func diagnostic(stderr string) string {
	fallback := ""
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if progressOnly(line) {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "fatal:") || strings.HasPrefix(lower, "error:") {
			return truncate(line)
		}
		if fallback == "" {
			fallback = line
		}
	}
	return truncate(fallback)
}

// subcommand returns the first argument that is not a global option.
func subcommand(args []string) string {
	for index := 0; index < len(args); index++ {
		if args[index] == "-c" {
			index++
			continue
		}
		if !strings.HasPrefix(args[index], "-") {
			return args[index]
		}
	}
	return "?"
}

// gitEnvironment removes inherited Git overrides that would retarget the
// command at another repository, file tree or index, and disables everything
// that could prompt, fetch on demand or take an optional lock.
func gitEnvironment() []string {
	env := make([]string, 0, len(os.Environ())+8)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_NAMESPACE", "GIT_PREFIX", "GIT_CEILING_DIRECTORIES":
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_ASKPASS_REQUIRE=0",
		"GIT_PROTOCOL_FROM_USER=0",
		"GIT_NO_LAZY_FETCH=1",
	)
}

// run executes one Git command and returns its raw stdout. Raw output keeps the
// NUL separators of -z formats intact; callers trim when they asked for text.
func (r repository) run(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = readTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", append([]string{"-c", longPathsOption}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = gitEnvironment()
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil && ctx.Err() == nil {
			return "", fmt.Errorf("git %s 超时（%s）", subcommand(args), timeout)
		}
		return "", &gitError{args: args, stderr: stderr.String(), err: err}
	}
	return stdout.String(), nil
}

// text runs one Git command and returns trimmed stdout.
func (r repository) text(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	out, err := r.run(ctx, timeout, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// plainPath reports whether value is a single absolute path Git can accept as a
// positional argument without being mistaken for an option.
func plainPath(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.HasPrefix(value, "-") && filepath.IsAbs(value)
}
