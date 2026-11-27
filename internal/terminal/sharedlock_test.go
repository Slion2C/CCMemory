package terminal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

// sharedManager builds a manager that can launch without spawning a worker.
func sharedManager(t *testing.T, dataDir, sharedDir, mode string) *Manager {
	t.Helper()
	m, err := New(dataDir, preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], _ = os.Executable()
	m.Executables["claude"], _ = os.Executable()
	m.Open = func(string, string) error { return nil }
	m.SnapshotNative = func() ([]sessions.Session, error) { return nil, nil }
	m.SharedLockDir = sharedDir
	m.OwnerMode = mode
	return m
}

// holdShared simulates the other AgentRepo instance running one native copy.
func holdShared(t *testing.T, dir string, owner SharedOwner) func() {
	t.Helper()
	lock, err := HoldSharedLock(dir, SharedLockKeyFor(owner.Agent, owner.SessionID, owner.CWD, owner.Home), owner)
	if err != nil {
		t.Fatalf("hold shared lock: %v", err)
	}
	return func() {
		ReleaseSharedLock(lock, dir, SharedLockKeyFor(owner.Agent, owner.SessionID, owner.CWD, owner.Home))
	}
}

func TestSharedLockBlocksTheOtherInstanceWithNamedHolder(t *testing.T) {
	shared := t.TempDir()
	home, cwd := t.TempDir(), t.TempDir()
	const id = "01a1cee4-cc67-7681-984f-24c879c5275a"

	release := holdShared(t, shared, SharedOwner{Mode: OwnerModeLocal, Agent: "codex", SessionID: id, CWD: cwd, Home: home, LaunchID: "launch-1", PID: os.Getpid(), Created: time.Now().UTC()})
	defer release()

	runner := sharedManager(t, t.TempDir(), shared, OwnerModeRunner)
	_, err := runner.Launch(sessions.Key("codex", id), "codex", id, cwd, home)
	launchErr, ok := err.(*LaunchError)
	if !ok || launchErr.Reason != "native_busy" {
		t.Fatalf("expected native_busy, got %v", err)
	}
	if !strings.Contains(launchErr.Message, "本地模式") {
		t.Fatalf("message must name the holder: %q", launchErr.Message)
	}
	// A refused shared-fence launch leaves no reservation behind.
	entries, readErr := os.ReadDir(filepath.Join(runner.Dir, "launches"))
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("refused launch left artifacts: %v %v", entries, readErr)
	}
}

func TestSharedLockNamesTheRunnerForLocal(t *testing.T) {
	shared := t.TempDir()
	home, cwd := t.TempDir(), t.TempDir()
	const id = "01a1cee4-cc67-7681-984f-24c879c5275a"
	release := holdShared(t, shared, SharedOwner{Mode: OwnerModeRunner, Agent: "codex", SessionID: id, CWD: cwd, Home: home})
	defer release()

	local := sharedManager(t, t.TempDir(), shared, OwnerModeLocal)
	_, err := local.Launch(sessions.Key("codex", id), "codex", id, cwd, home)
	launchErr, ok := err.(*LaunchError)
	if !ok || launchErr.Reason != "native_busy" || !strings.Contains(launchErr.Message, "Hub Runner") {
		t.Fatalf("message = %v", err)
	}
}

func TestSharedLockIgnoresAStaleOwnerRecord(t *testing.T) {
	shared := t.TempDir()
	home, cwd := t.TempDir(), t.TempDir()
	const id = "01a1cee4-cc67-7681-984f-24c879c5275a"
	key := SharedLockKeyFor("codex", id, cwd, home)
	raw, err := json.Marshal(SharedOwner{Mode: OwnerModeRunner, Agent: "codex", SessionID: id, CWD: cwd, Home: home})
	if err != nil {
		t.Fatal(err)
	}
	// The owner file survives a crash; no lock is held, so the session is free.
	if err := writeOwnerFile(filepath.Join(shared, key+".owner.json"), raw); err != nil {
		t.Fatal(err)
	}
	local := sharedManager(t, t.TempDir(), shared, OwnerModeLocal)
	if _, err := local.Launch(sessions.Key("codex", id), "codex", id, cwd, home); err != nil {
		t.Fatalf("stale owner record blocked the launch: %v", err)
	}
}

func TestSharedLockDoesNotBlockAnotherHome(t *testing.T) {
	shared := t.TempDir()
	home, cwd := t.TempDir(), t.TempDir()
	const id = "01a1cee4-cc67-7681-984f-24c879c5275a"
	release := holdShared(t, shared, SharedOwner{Mode: OwnerModeLocal, Agent: "codex", SessionID: id, CWD: cwd, Home: home})
	defer release()

	local := sharedManager(t, t.TempDir(), shared, OwnerModeLocal)
	if _, err := local.Launch(sessions.Key("codex", id), "codex", id, cwd, t.TempDir()); err != nil {
		t.Fatalf("another native home must not be affected: %v", err)
	}
}

func TestSharedLockBlocksANewSessionInTheSameDirectory(t *testing.T) {
	shared := t.TempDir()
	home, cwd := t.TempDir(), t.TempDir()
	const id = "01a1cee4-cc67-7681-984f-24c879c5275a"
	release := holdShared(t, shared, SharedOwner{Mode: OwnerModeRunner, Agent: "codex", SessionID: id, CWD: cwd, Home: home})
	defer release()

	local := sharedManager(t, t.TempDir(), shared, OwnerModeLocal)
	_, err := local.Launch("", "codex", "", cwd, home)
	launchErr, ok := err.(*LaunchError)
	if !ok || launchErr.Reason != "native_busy" {
		t.Fatalf("new session in a busy directory: %v", err)
	}
}

func TestSharedLockAllowsTwoExistingSessionsInOneDirectory(t *testing.T) {
	shared := t.TempDir()
	home, cwd := t.TempDir(), t.TempDir()
	const held = "01a1cee4-cc67-7681-984f-24c879c5275a"
	const other = "01a1ef3f-e5a6-7253-a859-245cadfb4ae2"
	release := holdShared(t, shared, SharedOwner{Mode: OwnerModeRunner, Agent: "codex", SessionID: held, CWD: cwd, Home: home})
	defer release()

	local := sharedManager(t, t.TempDir(), shared, OwnerModeLocal)
	if _, err := local.Launch(sessions.Key("codex", other), "codex", other, cwd, home); err != nil {
		t.Fatalf("a different conversation in one directory must be allowed: %v", err)
	}
}

func TestSharedConflictNeedsAConfiguredDirectory(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	const id = "01a1cee4-cc67-7681-984f-24c879c5275a"
	m := sharedManager(t, t.TempDir(), "", OwnerModeLocal)
	if _, err := m.Launch(sessions.Key("codex", id), "codex", id, cwd, home); err != nil {
		t.Fatalf("unconfigured shared fence must not block: %v", err)
	}
}
