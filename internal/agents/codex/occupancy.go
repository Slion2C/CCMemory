package codex

import (
	"errors"
	"os"
	"path/filepath"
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
