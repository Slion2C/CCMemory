package opencode

import (
	"os"
	"path/filepath"
	"testing"

	command "agentrepo/internal/agents/command"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/sessionfs"
)

// TestRealOpenCodeDiscoveryAndHistory runs the production ExecRunner against
// the installed OpenCode CLI and the user's default home. It is read-only:
// only `opencode api --standalone GET …` requests are issued, and derived logs
// go to a temporary directory.
func TestRealOpenCodeDiscoveryAndHistory(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_OPENCODE") != "1" {
		t.Skip("set AGENTREPO_REAL_OPENCODE=1 to run against the installed opencode")
	}
	home, err := State{}.ResolveHome("")
	if err != nil {
		t.Fatal(err)
	}
	adapter := Transcript{Runner: ExecRunner{Bin: os.Getenv("AGENTREPO_OPENCODE_BIN")}}
	catalog := sessionfs.New([]sessions.Root{{Agent: Agent, Home: home}}, adapter)
	catalog.DerivedDir = t.TempDir()
	items, warnings := catalog.Refresh()
	for _, w := range warnings {
		t.Logf("warning: %s", w)
	}
	if len(items) == 0 {
		t.Fatal("no OpenCode sessions discovered")
	}
	for _, item := range items {
		history, err := sessionfs.ReadHistory(item, 0, adapter)
		if err != nil {
			t.Fatalf("history %s: %v", item.ID, err)
		}
		t.Logf("session %s cwd=%s title=%q file=%s messages=%d warnings=%v",
			item.ID, item.CWD, item.Title, filepath.Base(item.File), len(history.Messages), history.Warnings)
		for _, m := range history.Messages {
			kind := ""
			if m.Meta != nil {
				kind = string(m.Meta.Kind)
			}
			t.Logf("  %-9s %-12s %.80q", m.Role, kind, m.Text)
		}
		if len(history.Warnings) != 0 {
			t.Errorf("session %s: unexpected history warnings %v", item.ID, history.Warnings)
		}
	}
}

// TestRealOpenCodeResolve checks the executable resolution and supervised
// launch arguments against the installed CLI.
func TestRealOpenCodeResolve(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_OPENCODE") != "1" {
		t.Skip("set AGENTREPO_REAL_OPENCODE=1 to run against the installed opencode")
	}
	exe, err := command.Resolve(CLI, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("resolved %s", exe)
	if got := command.ManagedArgs(CLI, exe, Transcript{}.ResumeArgs("ses_probe000000000000000000")); len(got) != 3 || got[0] != "--standalone" || got[1] != "--session" {
		t.Fatalf("resume args = %v", got)
	}
	if got := command.ManagedArgs(CLI, exe, nil); len(got) != 1 || got[0] != "--standalone" {
		t.Fatalf("new session args = %v", got)
	}
}
