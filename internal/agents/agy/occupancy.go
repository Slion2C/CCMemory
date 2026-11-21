package agy

import (
	"errors"
	"os"
	"path/filepath"

	"agentrepo/internal/sessions"
)

const presenceDir = "presence"

// WriterLockPath returns the lock file agy holds while a native client owns
// one conversation. An empty home or session ID yields an empty path.
func WriterLockPath(home, sessionID string) string {
	if home == "" || sessionID == "" {
		return ""
	}
	return filepath.Join(home, presenceDir, sessionID+".lock")
}

// WriterHold reports whether another client currently holds the presence lock
// at path. A missing file, or a file that accepts a non-blocking exclusive
// lock, means no holder.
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

// NativeSessionOccupied reports whether another native agy client holds the
// presence lock for item. Probe errors leave occupancy unknown, so only a
// proven holder blocks a launch.
func NativeSessionOccupied(home string, item sessions.Session) bool {
	if home == "" || item.Agent != Agent || item.ID == "" {
		return false
	}
	held, err := WriterHold(WriterLockPath(home, item.ID))
	return err == nil && held
}
