package terminal

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/terminal/internal/records"
)

func TestLaunchSameNativeIDInDifferentHomes(t *testing.T) {
	m, err := New(t.TempDir(), preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	opens := 0
	m.Open = func(string, string) error { opens++; return nil }
	cwd, originalHome, forkHome := t.TempDir(), t.TempDir(), t.TempDir()
	const key = "same-native-catalog-key"
	const id = "e687ab50-c30f-4fa8-9783-4524a1cded4f"
	original, err := m.Launch(key, "codex", id, cwd, originalHome)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := m.Launch(key, "codex", id, cwd, forkHome)
	if err != nil {
		t.Fatalf("fork in a separate native home must launch alongside original: %v", err)
	}
	if original.ID == fork.ID || original.Key != key || fork.Key != key || opens != 2 {
		t.Fatalf("distinct launches must preserve catalog key: original=%+v fork=%+v opens=%d", original, fork, opens)
	}
	for _, copy := range []struct{ home, launchID string }{{originalHome, original.ID}, {forkHome, fork.ID}} {
		// Another catalog alias still names the same physical native copy.
		_, err := m.Launch("another-catalog-key", "codex", id, cwd, copy.home+string(filepath.Separator))
		blockingID, _, ok := ConflictDetails(err)
		if !ok || blockingID != copy.launchID {
			t.Fatalf("same native copy must block on its own launch: id=%q err=%v", blockingID, err)
		}
	}
	if opens != 2 {
		t.Fatalf("duplicate workers opened: %d", opens)
	}
}

func TestNativeCopyLockPreservesLegacyWorker(t *testing.T) {
	m, err := New(t.TempDir(), preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m.Open = func(string, string) error { return nil }
	old := Spec{ID: strings.Repeat("a", 32), Key: "legacy-key", Agent: "codex", SessionID: "e687ab50-c30f-4fa8-9783-4524a1cded4f", CWD: t.TempDir(), Home: t.TempDir(), Created: time.Now().UTC()}
	path := filepath.Join(records.LaunchesDir(m.Dir), old.ID+".json")
	if err := records.Write(path, old); err != nil {
		t.Fatal(err)
	}
	if err := records.Write(records.StatePathFor(path), State{Status: StatusRunning}); err != nil {
		t.Fatal(err)
	}
	lock, err := records.HoldSessionLock(old.Key, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { records.ReleaseSessionLock(lock) })
	if _, err := m.Launch(old.Key, old.Agent, old.SessionID, old.CWD, t.TempDir()); err != nil {
		t.Fatalf("legacy worker in another home blocked fork: %v", err)
	}
	if _, err := m.Launch(old.Key, old.Agent, old.SessionID, old.CWD, old.Home); err == nil {
		t.Fatal("legacy worker did not fence its own native copy")
	}
	if err := m.Acknowledge(old.ID); err == nil {
		t.Fatal("acknowledged a live legacy worker")
	}
	launch, ok := m.launchForID(old.ID)
	if !ok || launch.Status != StatusRunning || !records.WorkerLockHeld(m.Dir, old.Key) {
		t.Fatalf("legacy worker was disturbed: %+v", launch)
	}
	// A missing legacy record cannot be assumed to belong to a different home.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Launch(old.Key, old.Agent, old.SessionID, old.CWD, t.TempDir()); err == nil {
		t.Fatal("unexplained live legacy lock did not fence launch")
	}
}

func TestNativeCopyHomeAliasesDoNotBypassLock(t *testing.T) {
	m, err := New(t.TempDir(), preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m.Open = func(string, string) error { return nil }
	home, cwd := t.TempDir(), t.TempDir()
	const id = "e687ab50-c30f-4fa8-9783-4524a1cded4f"
	first, err := m.Launch("first-key", "codex", id, cwd, home)
	if err != nil {
		t.Fatal(err)
	}
	aliases := []string{home + string(filepath.Separator), filepath.Join(home, "child", "..")}
	if runtime.GOOS == "windows" {
		aliases = append(aliases, strings.ToUpper(home))
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, link); err == nil {
		aliases = append(aliases, link)
	} else {
		t.Logf("symlink alias unavailable: %v", err)
	}
	for _, alias := range aliases {
		_, err := m.Launch("alias-key", "codex", id, cwd, alias)
		if blockingID, _, ok := ConflictDetails(err); !ok || blockingID != first.ID {
			t.Fatalf("home alias %s bypassed native copy lock: %v", alias, err)
		}
	}
}
