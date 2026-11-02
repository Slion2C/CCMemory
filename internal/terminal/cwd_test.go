package terminal

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrepareCWDIsTheSingleWorkingDirectoryRule covers every problem class and
// the message users see from resume, new-session and the worker. The HTTP
// server maps the same classes to 400/409 instead of re-implementing the checks.
func TestPrepareCWDIsTheSingleWorkingDirectoryRule(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "not-a-dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleaned, err := PrepareCWD(dir + string(os.PathSeparator))
	if err != nil {
		t.Fatalf("valid directory: %v", err)
	}
	if cleaned != filepath.Clean(dir) {
		t.Fatalf("PrepareCWD(%q) = %q, want %q", dir, cleaned, filepath.Clean(dir))
	}

	cases := []struct {
		name    string
		cwd     string
		problem CWDProblem
		message string
	}{
		{name: "empty", cwd: "", problem: CWDEmpty, message: "工作目录"},
		{name: "relative", cwd: "work", problem: CWDNotAbsolute, message: "绝对路径"},
		{name: "missing", cwd: filepath.Join(dir, "gone"), problem: CWDNotExist, message: "不存在"},
		{name: "file", cwd: file, problem: CWDNotDir, message: "不是目录"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := PrepareCWD(c.cwd)
			var problem *CWDError
			if !errors.As(err, &problem) {
				t.Fatalf("error %v is not a CWDError", err)
			}
			if problem.Problem != c.problem {
				t.Fatalf("problem = %v, want %v", problem.Problem, c.problem)
			}
			if !strings.Contains(err.Error(), c.message) {
				t.Fatalf("message %q does not mention %q", err.Error(), c.message)
			}
		})
	}
}
