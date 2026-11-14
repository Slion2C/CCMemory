package terminal

import (
	"agentrepo/internal/sessions"
	"os"
	"testing"
)

func TestNewLaunchBindingSurvivesManagerRestart(t *testing.T) {
	dir, cwd, home := t.TempDir(), t.TempDir(), t.TempDir()
	m, err := New(dir, preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], _ = os.Executable()
	m.Open = func(string, string) error { return nil }
	m.SnapshotNative = func() ([]sessions.Session, error) { return []sessions.Session{{ID: "existing", Agent: "codex"}}, nil }
	launch, err := m.Launch("", "codex", "", cwd, home)
	if err != nil {
		t.Fatal(err)
	}
	if launch.Key != newSessionKey("codex", cwd) || !launch.DiscoveryReady {
		t.Fatalf("not a real new launch: %+v", launch)
	}
	item := sessions.Session{Key: "native-new", ID: "new-id", Agent: "codex", CWD: cwd, Home: home}
	old := item
	old.ID = "existing"
	if err := m.BindSession(launch.ID, old); err == nil {
		t.Fatal("bound pre-existing session")
	}
	if err := m.BindSession(launch.ID, item); err != nil {
		t.Fatal(err)
	}
	other := item
	other.ID = "other"
	other.Key = "other-key"
	if err := m.BindSession(launch.ID, other); err == nil {
		t.Fatal("binding changed identity")
	}
	restarted, err := New(dir, preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	states := restarted.States()
	if len(states) != 1 || states[0].Key != item.Key || states[0].NativeSessionID != item.ID {
		t.Fatalf("binding lost: %+v", states)
	}
}
