package app

import (
	"os"
	"path/filepath"
)

// DefaultSharedLockDir is the cross-instance native-session fence shared by Local
// mode and a Hub Runner on the same machine. The CLI applies it, so tests that
// build a Config directly stay isolated. It lives in the user cache directory,
// never inside an Agent's native home.
func DefaultSharedLockDir() string {
	cache, err := os.UserCacheDir()
	if err != nil || cache == "" {
		return ""
	}
	return filepath.Join(cache, "AgentRepo", "native-locks")
}
