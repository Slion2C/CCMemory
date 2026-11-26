package terminal

import (
	"os"
	"strings"

	"agentrepo/internal/platform/pathidentity"
)

// sharedConflict refuses a launch whose native copy is already running in the
// other AgentRepo instance on this machine. The shared directory is only a
// fence: it never replaces the per-data-directory worker lock, and a stale
// owner record without a held lock is ignored.
func (m *Manager) sharedConflict(spec Spec) error {
	if m.SharedLockDir == "" {
		return nil
	}
	if owner, held := ProbeSharedLock(m.SharedLockDir, spec.SessionLockKey()); held {
		return &LaunchError{Reason: "native_busy", Message: sharedConflictMessage(owner)}
	}
	// A resumed session and a new session in the same directory would drive one
	// native conversation from two processes. Two existing sessions may share a
	// directory, so the mixed case is the only conflict here.
	holder, found := m.sharedCWDLock(spec)
	if !found {
		return nil
	}
	if spec.SessionID == "" {
		return &LaunchError{Reason: "native_busy", Message: sharedConflictMessage(holder)}
	}
	return &LaunchError{Reason: "native_busy", Message: sharedConflictMessage(holder)}
}

// sharedCWDLock finds a held shared lock for the same agent, native home and
// working directory. Only locks that are actually held count, so a crashed
// instance cannot keep blocking a directory.
func (m *Manager) sharedCWDLock(spec Spec) (sharedOwner, bool) {
	entries, err := os.ReadDir(m.SharedLockDir)
	if err != nil {
		return sharedOwner{}, false
	}
	ownHome := pathidentity.CanonicalHome(spec.Home)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".owner.json") {
			continue
		}
		lockKey := strings.TrimSuffix(name, ".owner.json")
		if lockKey == spec.SessionLockKey() {
			continue
		}
		owner, held := ProbeSharedLock(m.SharedLockDir, lockKey)
		if !held {
			continue
		}
		if owner.Agent != spec.Agent {
			continue
		}
		if !sameSharedHome(pathidentity.CanonicalHome(owner.Home), ownHome) {
			continue
		}
		if !sameCWD(owner.CWD, spec.CWD) {
			continue
		}
		// Both sides already carry a native session ID: they are different
		// conversations in one directory and may run side by side.
		if spec.SessionID != "" && owner.SessionID != "" {
			continue
		}
		return owner, true
	}
	return sharedOwner{}, false
}

// SharedLockKeyFor exposes the native-copy identity a caller must probe for an
// Agent, native session ID, working directory and home. Runner code uses it to
// check the shared fence before it starts a managed Agent.
func SharedLockKeyFor(agent, sessionID, cwd, home string) string {
	return nativeCopyLockKey(Spec{Agent: agent, SessionID: sessionID, CWD: cwd, Home: home})
}

// SharedLockMessageFor renders the operator-facing message for a holder that a
// caller observed through ProbeSharedLock.
func SharedLockMessageFor(owner SharedOwner) string {
	return holderMessage(owner)
}

// SharedOwner is the descriptive record of a held shared lock.
type SharedOwner = sharedOwner
