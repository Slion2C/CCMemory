package terminal

import (
	"fmt"
	"os"
	"path/filepath"
)

// CWDProblem classifies why a native working directory cannot be used. Callers
// map the class to their own status code (the HTTP server treats malformed
// input as 400 and a missing/inaccessible directory as 409) while the message
// stays the same everywhere.
type CWDProblem int

const (
	// CWDEmpty marks a missing working directory.
	CWDEmpty CWDProblem = iota
	// CWDNotAbsolute marks a relative path.
	CWDNotAbsolute
	// CWDUnresolvable marks a path the OS cannot make absolute.
	CWDUnresolvable
	// CWDNotExist marks a directory that does not exist.
	CWDNotExist
	// CWDAccess marks a directory the process cannot inspect.
	CWDAccess
	// CWDNotDir marks a path that exists but is not a directory.
	CWDNotDir
)

// CWDError is the single working-directory validation error. The message is
// user-facing Chinese and is what resume, new-session and the worker all show.
type CWDError struct {
	CWD     string
	Problem CWDProblem
	Err     error
}

func (e *CWDError) Error() string {
	switch e.Problem {
	case CWDEmpty:
		return "工作目录不能为空"
	case CWDNotAbsolute:
		return fmt.Sprintf("工作目录必须是绝对路径：%s", e.CWD)
	case CWDUnresolvable:
		return fmt.Sprintf("无法解析工作目录：%v", e.Err)
	case CWDNotExist:
		return fmt.Sprintf("工作目录不存在：%s（请先创建或恢复该目录后再重试）", e.CWD)
	case CWDAccess:
		return fmt.Sprintf("无法访问工作目录：%s（%v）", e.CWD, e.Err)
	default:
		return fmt.Sprintf("工作目录不是目录：%s", e.CWD)
	}
}

func (e *CWDError) Unwrap() error { return e.Err }

// PrepareCWD normalizes and validates an existing native working directory.
// It is the only implementation of that rule: Build, Command and POST /api/new
// all call it instead of repeating their own IsAbs/Stat/IsDir sequence.
func PrepareCWD(cwd string) (string, error) {
	if cwd == "" {
		return "", &CWDError{Problem: CWDEmpty}
	}
	if !filepath.IsAbs(cwd) {
		return "", &CWDError{CWD: cwd, Problem: CWDNotAbsolute}
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", &CWDError{CWD: cwd, Problem: CWDUnresolvable, Err: err}
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	switch {
	case err != nil && os.IsNotExist(err):
		return "", &CWDError{CWD: abs, Problem: CWDNotExist, Err: err}
	case err != nil:
		return "", &CWDError{CWD: abs, Problem: CWDAccess, Err: err}
	case !info.IsDir():
		return "", &CWDError{CWD: abs, Problem: CWDNotDir}
	}
	return abs, nil
}
