package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
)

const preflightSessionID = "01a18d6f-a029-7690-92fe-96476f11c38b"

func localPreflightManager(t *testing.T) (*terminal.Manager, string, string) {
	t.Helper()
	m, err := terminal.New(t.TempDir(), codex.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return m, t.TempDir(), home
}

func assertNoPreflightArtifacts(t *testing.T, m *terminal.Manager) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(m.Dir, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("preflight created launch/reservation artifacts: %v", entries)
	}
}

func TestLocalPreflightErrorsFailClosedWithoutClaimingBusy(t *testing.T) {
	for _, problem := range []error{os.ErrPermission, errors.New("injected probe failure")} {
		t.Run(problem.Error(), func(t *testing.T) {
			m, cwd, home := localPreflightManager(t)
			opened := false
			m.Open = func(string, string) error { opened = true; return nil }
			m.SetPreflight(localSessionPreflight(agentcatalog.Default(), func(path string) (bool, error) {
				if path != codex.WriterLockPath(home, preflightSessionID) {
					t.Fatalf("probe path = %q", path)
				}
				return false, problem
			}))
			_, err := m.Launch(sessions.Key("codex", preflightSessionID), "codex", preflightSessionID, cwd, home)
			if terminal.FailureReason(err) != "native_probe_unknown" || !strings.Contains(err.Error(), problem.Error()) || opened {
				t.Fatalf("unknown probe: opened=%v err=%v", opened, err)
			}
			assertNoPreflightArtifacts(t, m)
		})
	}
}

func TestLocalPreflightNewSessionBypassesExistingThreadProbe(t *testing.T) {
	m, cwd, home := localPreflightManager(t)
	probed, opened := false, false
	m.SetPreflight(localSessionPreflight(agentcatalog.Default(), func(string) (bool, error) {
		probed = true
		return true, os.ErrPermission
	}))
	m.Open = func(string, string) error { opened = true; return nil }
	launch, err := m.Launch("", "codex", "", cwd, home)
	if err != nil || probed || !opened || launch.ID == "" {
		t.Fatalf("new launch: probed=%v opened=%v launch=%+v err=%v", probed, opened, launch, err)
	}
}

// Claude has no native writer-lock adapter here. Preserve its existing launch
// behavior without presenting an occupancy or ownership claim.
func TestLocalPreflightClaudeHasNoNativeProbe(t *testing.T) {
	check := localSessionPreflight(agentcatalog.Default(), func(string) (bool, error) {
		t.Fatal("Claude must not use the Codex probe")
		return false, nil
	})
	if err := check(terminal.Spec{Agent: "claude", SessionID: preflightSessionID}); err != nil {
		t.Fatal(err)
	}
}

func TestLocalPreflightInvalidHomeIsUnknown(t *testing.T) {
	for _, kind := range []string{"missing", "file"} {
		t.Run(kind, func(t *testing.T) {
			m, cwd, home := localPreflightManager(t)
			path := filepath.Join(home, kind)
			if kind == "file" {
				if err := os.WriteFile(path, []byte("not a home"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			m.SetPreflight(localSessionPreflight(agentcatalog.Default(), func(string) (bool, error) {
				t.Fatal("invalid home must not reach native probe")
				return false, nil
			}))
			m.Open = func(string, string) error { t.Fatal("unexpected worker"); return nil }
			_, err := m.Launch(sessions.Key("codex", preflightSessionID), "codex", preflightSessionID, cwd, path)
			if terminal.FailureReason(err) != "native_probe_unknown" {
				t.Fatalf("invalid home: %v", err)
			}
			assertNoPreflightArtifacts(t, m)
		})
	}
}

func TestLocalPreflightMissingHomeIsUnknown(t *testing.T) {
	m, cwd, _ := localPreflightManager(t)
	m.SetPreflight(localSessionPreflight(agentcatalog.Default(), func(string) (bool, error) {
		t.Fatal("probe must not guess a missing native home")
		return false, nil
	}))
	m.Open = func(string, string) error { t.Fatal("unexpected worker"); return nil }
	_, err := m.Launch(sessions.Key("codex", preflightSessionID), "codex", preflightSessionID, cwd, "")
	if terminal.FailureReason(err) != "native_probe_unknown" {
		t.Fatalf("missing home: %v", err)
	}
	assertNoPreflightArtifacts(t, m)
}
