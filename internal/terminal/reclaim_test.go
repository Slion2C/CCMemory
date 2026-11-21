package terminal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	records "agentrepo/internal/terminal/internal/records"
)

const reclaimSessionID = "01a1cee4-cc67-7681-984f-24c879c5275a"

// seedVanishedLaunch writes the registry files a crashed worker leaves behind:
// a spec, a state that still claims running, and the launch reservation. No
// worker lock exists, which is the only fact that proves the worker is gone.
func seedVanishedLaunch(t *testing.T, m *Manager, sessionID, cwd, home string, age time.Duration) string {
	t.Helper()
	spec, err := Build("codex", sessionID, cwd, home, m.Executables["codex"], m.adapters...)
	if err != nil {
		t.Fatal(err)
	}
	spec.Key = sessions.Key("codex", sessionID)
	spec.LockKey = nativeCopyLockKey(spec)
	spec.ID = "crashedworker0000000000000000000"
	spec.Created = time.Now().UTC().Add(-age)
	specText, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	launchDir := records.LaunchesDir(m.Dir)
	if err := os.WriteFile(filepath.Join(launchDir, spec.ID+".json"), specText, 0o600); err != nil {
		t.Fatal(err)
	}
	state := State{ID: spec.ID, Key: spec.Key, Agent: spec.Agent, CWD: spec.CWD, Status: StatusRunning, Created: spec.Created, Updated: spec.Created}
	stateText, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launchDir, spec.ID+".state"), stateText, 0o600); err != nil {
		t.Fatal(err)
	}
	reservePath, err := records.ReservationPath(m.Dir, spec.SessionLockKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reservePath, []byte(`{"id":"`+spec.ID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return spec.ID
}

func TestLaunchReclaimsAVanishedWorker(t *testing.T) {
	m := sharedManager(t, t.TempDir(), "", OwnerModeLocal)
	cwd, home := t.TempDir(), t.TempDir()
	id := seedVanishedLaunch(t, m, reclaimSessionID, cwd, home, 10*time.Minute)

	launch, err := m.Launch(sessions.Key("codex", reclaimSessionID), "codex", reclaimSessionID, cwd, home)
	if err != nil {
		t.Fatalf("a vanished worker must not wedge the session forever: %v", err)
	}
	if launch.ID == id {
		t.Fatalf("reclaim reused the crashed record: %+v", launch)
	}
}

func TestLaunchKeepsABlockingRecordWithinTheStartupGrace(t *testing.T) {
	m := sharedManager(t, t.TempDir(), "", OwnerModeLocal)
	cwd, home := t.TempDir(), t.TempDir()
	// A fresh record may belong to a worker that has not taken its lock yet.
	seedVanishedLaunch(t, m, reclaimSessionID, cwd, home, time.Second)

	_, err := m.Launch(sessions.Key("codex", reclaimSessionID), "codex", reclaimSessionID, cwd, home)
	if err == nil {
		t.Fatal("a starting launch must still block")
	}
}

func TestLaunchDoesNotReclaimAHeldWorker(t *testing.T) {
	m := sharedManager(t, t.TempDir(), "", OwnerModeLocal)
	cwd, home := t.TempDir(), t.TempDir()
	id := seedVanishedLaunch(t, m, reclaimSessionID, cwd, home, 10*time.Minute)
	spec, err := records.Read[Spec](filepath.Join(records.LaunchesDir(m.Dir), id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := records.HoldSessionLock(spec.SessionLockKey(), filepath.Join(records.LaunchesDir(m.Dir), id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	defer records.ReleaseSessionLock(lock)

	if _, err := m.Launch(sessions.Key("codex", reclaimSessionID), "codex", reclaimSessionID, cwd, home); err == nil {
		t.Fatal("a live worker lock must still block")
	}
}

func TestLaunchReclaimsAVanishedNewSessionInTheSameDirectory(t *testing.T) {
	m := sharedManager(t, t.TempDir(), "", OwnerModeLocal)
	cwd, home := t.TempDir(), t.TempDir()
	// A new session is keyed on the directory, so the crashed record's key and
	// the retry's key differ; the reclaim has to follow the directory rule too.
	seedVanishedLaunch(t, m, "", cwd, home, 10*time.Minute)
	if _, err := m.Launch("", "codex", "", cwd, home); err != nil {
		t.Fatalf("new session in a reclaimed directory: %v", err)
	}
}
