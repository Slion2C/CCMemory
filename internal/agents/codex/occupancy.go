package codex

import (
	"errors"
	"os"
	"path/filepath"

	"agentrepo/internal/sessions"
)

// WriterLocksDir is the per-home directory Codex uses for its thread writer locks.
const WriterLocksDir = "thread-writer-locks"

// WriterLockPath is the lock file Codex holds while a client owns one thread. An empty
// home or session ID yields an empty path, which WriterHold treats as unheld.
func WriterLockPath(home, sessionID string) string {
	if home == "" || sessionID == "" {
		return ""
	}
	return filepath.Join(home, WriterLocksDir, sessionID+".lock")
}

// WriterHold reports whether another client currently holds the thread writer lock at
// path. A missing file, or a file that can still be opened exclusively, means no holder.
// A failed exclusive open means a holder. Any other failure returns err, so the caller
// can treat occupancy as unknown and keep going instead of blocking the launch.
func WriterHold(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return probeWriterLock(path)
}

// NativeSessionOccupied reports whether another Codex client holds the thread
// writer lock for item. It probes the actual native ID, never the opaque catalog
// key. Probe errors leave occupancy unknown, so only a proven holder blocks a
// launch.
func NativeSessionOccupied(home string, item sessions.Session) bool {
	if home == "" || item.Agent != CodexAgent || item.ID == "" {
		return false
	}
	held, err := WriterHold(WriterLockPath(home, item.ID))
	return err == nil && held
}
