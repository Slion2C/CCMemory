package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"strings"

	"agentrepo/internal/terminal/internal/records"
)

// A fork can retain the same native UUID in a different home. Its catalog key
// therefore cannot identify the worker lock. Persist the lock identity so status
// probes and cleanup keep using the same lock even if a path later changes.
func nativeCopyLockKey(spec Spec) string {
	if spec.Home == "" {
		return spec.Key
	}
	id := spec.SessionID
	if id == "" {
		id = newSessionKey(spec.Agent, spec.CWD)
	}
	sum := sha256.Sum256([]byte(spec.Agent + "\x00" + id + "\x00" + canonicalNativeHome(spec.Home)))
	return "copy-" + hex.EncodeToString(sum[:])
}

func canonicalNativeHome(home string) string {
	if absolute, err := filepath.Abs(home); err == nil {
		home = absolute
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	home = filepath.Clean(home)
	if runtime.GOOS == "windows" {
		home = strings.ToLower(home)
	}
	return home
}

func differentNativeHomes(a, b Spec) bool {
	return a.Home != "" && b.Home != "" && canonicalNativeHome(a.Home) != canonicalNativeHome(b.Home)
}

func sameNativeCopy(a, b Spec) bool {
	if a.Home == "" || b.Home == "" {
		// Old records without a home cannot establish that these are distinct
		// copies. Preserve the existing conservative catalog-key fence.
		return a.Key == b.Key
	}
	return nativeCopyLockKey(a) == nativeCopyLockKey(b)
}

// A legacy worker still holds the catalog-key lock. A readable live record in
// another home explains that lock and must not block a fork. An unexplained
// lock must continue to fence starts; upgrading must not bypass a live worker.
func (m *Manager) unattributedLegacyLock(spec Spec) bool {
	if spec.SessionLockKey() == spec.Key || !records.WorkerLockHeld(m.Dir, spec.Key) {
		return false
	}
	for _, record := range m.launchRecords() {
		if record.spec.SessionLockKey() == spec.Key && isLiveStatus(record.launch.Status) && differentNativeHomes(record.spec, spec) {
			return false
		}
	}
	return true
}
