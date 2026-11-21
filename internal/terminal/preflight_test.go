package terminal

import (
	command "agentrepo/internal/agents/command"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type preflightCommand struct{}

func (preflightCommand) Name() string                  { return "codex" }
func (preflightCommand) ResumeArgs(id string) []string { return []string{"resume", id} }
func (preflightCommand) CLI() command.CLI {
	return command.CLI{Name: "codex", HomeVars: []command.HomeVar{{Name: "CODEX_HOME"}}}
}

func TestManagerPreflightRunsBeforeReservationAndNewSessionSkips(t *testing.T) {
	m, err := New(t.TempDir(), preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd, home := t.TempDir(), t.TempDir()
	id := "01a18d6f-a029-7690-92fe-96476f11c38b"
	want := errors.New("injected preflight error")
	calls, opened := 0, 0
	m.SetPreflight(func(spec Spec) error {
		calls++
		if spec.Key != "opaque-catalog-key" || spec.SessionID != id || spec.Agent != "codex" || spec.Home != home || spec.CWD != cwd {
			t.Fatalf("preflight identity = %+v", spec)
		}
		return want
	})
	m.Open = func(string, string) error { opened++; return nil }
	_, err = m.Launch("opaque-catalog-key", "codex", id, cwd, home)
	if !errors.Is(err, want) || calls != 1 || opened != 0 {
		t.Fatalf("blocked: calls=%d opened=%d err=%v", calls, opened, err)
	}
	entries, err := os.ReadDir(filepath.Join(m.Dir, "launches"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("blocked artifacts = %v, %v", entries, err)
	}
	if _, err := m.Launch("", "codex", "", cwd, home); err != nil || calls != 1 || opened != 1 {
		t.Fatalf("new session: calls=%d opened=%d err=%v", calls, opened, err)
	}
}
