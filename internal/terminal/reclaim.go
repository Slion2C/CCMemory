package terminal

import (
	"errors"
	"os"
	"time"

	records "agentrepo/internal/terminal/internal/records"
)

// reclaimVanishedLocked clears registry records whose worker disappeared
// without writing a terminal state. Such a record is reported as unknown, which
// blocks every later open, and a Runner crash also leaves its reservation
// behind. `Acknowledge` exists for the desktop UI, but a Hub-driven session has
// no such control, so the runner would refuse that session forever.
//
// The rule stays conservative: only a record whose worker lock is free and that
// is older than the startup grace window is reclaimed. A launch that is still
// starting keeps its lock race intact, and a worker that is actually alive keeps
// holding its lock, so this can never release a live reservation. The caller has
// already run the native probe, so an Agent that outlived its worker would still
// be fenced by its own native lock.
//
// Caller holds m.mu.
func (m *Manager) reclaimVanishedLocked(spec Spec) error {
	for _, record := range m.launchRecords() {
		if record.launch.Status != StatusUnknown {
			continue
		}
		if !sameNativeCopy(record.spec, spec) && !sameLaunchDirectory(record.spec, spec) {
			continue
		}
		if records.WorkerLockHeld(m.Dir, record.spec.SessionLockKey()) || m.unattributedLegacyLock(record.spec) {
			continue
		}
		if !recordVanished(record) {
			continue
		}
		if err := m.markVanished(record); err != nil {
			return err
		}
	}
	return nil
}

// recordVanished reports whether a live-looking record is old enough to be
// treated as abandoned. A fresh record may belong to a launch whose worker has
// not taken its lock yet.
func recordVanished(record launchRecord) bool {
	started := record.spec.Created
	if state, ok := readState(records.StatePathFor(record.path)); ok {
		if !state.Updated.IsZero() {
			started = state.Updated
		}
		if !state.Created.IsZero() {
			started = state.Created
		}
	}
	if started.IsZero() {
		// No timestamp at all: fall back to the record's own age on disk.
		info, err := os.Stat(record.path)
		if err != nil {
			return false
		}
		started = info.ModTime()
	}
	return time.Since(started) > workerStartGrace
}

// markVanished writes the terminal state and drops the launch's stale
// reservation so a retry can claim the session again.
func (m *Manager) markVanished(record launchRecord) error {
	cleared := State{
		ID:      record.spec.ID,
		Key:     record.spec.Key,
		Agent:   record.spec.Agent,
		CWD:     record.spec.CWD,
		Status:  StatusExited,
		Created: record.spec.Created,
		Updated: time.Now().UTC(),
	}
	if err := records.Write(records.StatePathFor(record.path), cleared); err != nil {
		return err
	}
	reserve, err := records.ReservationPath(m.Dir, record.spec.SessionLockKey())
	if err != nil {
		return err
	}
	claim, exists, readErr := records.ReadReservation(reserve)
	if readErr != nil || !exists {
		return nil
	}
	if claim.ID != "" && claim.ID != record.spec.ID {
		return nil
	}
	if err := os.Remove(reserve); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// sameLaunchDirectory reuses the same-directory rule as blockingCWDLaunch:
// one effective executor for an agent and directory across a new and a resumed
// session.
func sameLaunchDirectory(left, right Spec) bool {
	if left.Agent != right.Agent || !sameCWD(left.CWD, right.CWD) || differentNativeHomes(left, right) {
		return false
	}
	return left.SessionID == "" || right.SessionID == ""
}
