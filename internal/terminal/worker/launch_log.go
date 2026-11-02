package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	terminal "agentrepo/internal/terminal"
)

// launchLogLimit bounds one worker diagnostic file. A worker writes only a
// handful of lines per launch, but an Agent that floods errors must never grow
// the log without bound: once the limit is crossed the current file is rotated
// once to <id>.log.1 and a fresh <id>.log starts.
const launchLogLimit = 64 << 10

// launchLog records worker diagnostics for one launch. Every launch writes
// <data-dir>/logs/<id>.log, including hidden launches: with no console window
// the log is the only post-mortem surface, so its stderr diagnostics must not go
// to the null device. The headless test seam (AGENTREPO_WORKER_STDIO=1) mirrors
// the same lines to stderr so the Playwright harness can still capture them.
type launchLog struct {
	mu     sync.Mutex
	path   string
	file   *os.File
	mirror bool
	size   int64
}

func newLaunchLog(specPath string, spec terminal.Spec) *launchLog {
	log := &launchLog{mirror: os.Getenv("AGENTREPO_WORKER_STDIO") == "1"}
	id := spec.ID
	if id == "" {
		id = strings.TrimSuffix(filepath.Base(specPath), filepath.Ext(specPath))
	}
	// <data-dir>/launches/<id>.json => <data-dir>/logs/<id>.log. Diagnostics are
	// best-effort: a failure to open the log falls back to stderr instead of
	// blocking the launch itself.
	dir := filepath.Join(filepath.Dir(filepath.Dir(specPath)), "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.mirror = true
		return log
	}
	path := filepath.Join(dir, id+".log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.mirror = true
		return log
	}
	log.path = path
	log.file = file
	if info, err := file.Stat(); err == nil {
		log.size = info.Size()
	}
	return log
}

// printf appends one timestamped line. Each call is atomic with respect to the
// rotation check, so a log file never exceeds launchLogLimit by more than one
// line.
func (l *launchLog) printf(format string, args ...any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	message := time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + " " +
		fmt.Sprintf(format, args...) + "\n"
	if l.file == nil {
		_, _ = os.Stderr.WriteString(message)
		return
	}
	if l.mirror {
		_, _ = os.Stderr.WriteString(message)
	}
	if l.size+int64(len(message)) > launchLogLimit {
		l.rotateLocked()
		if l.file == nil {
			_, _ = os.Stderr.WriteString(message)
			return
		}
	}
	n, err := l.file.WriteString(message)
	if err == nil {
		l.size += int64(n)
	}
}

// rotateLocked keeps exactly one previous generation. Renaming over an existing
// .1 fails on Windows, so the old generation is removed first.
func (l *launchLog) rotateLocked() {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	_ = os.Remove(l.path + ".1")
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		_ = os.Remove(l.path)
	}
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		l.mirror = true
		return
	}
	l.file = file
	l.size = 0
}

// Close releases the worker's log handle. It is safe to call on a nil logger.
func (l *launchLog) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}
