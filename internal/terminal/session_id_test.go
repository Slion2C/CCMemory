package terminal

import (
	"os"
	"strings"
	"testing"

	command "agentrepo/internal/agents/command"
)

type customIDCommandAdapter struct {
	name  string
	allow func(string) bool
}

func (a customIDCommandAdapter) Name() string                  { return a.name }
func (a customIDCommandAdapter) ResumeArgs(id string) []string { return []string{"-s", id} }
func (a customIDCommandAdapter) CLI() command.CLI              { return command.CLI{Name: a.name} }
func (a customIDCommandAdapter) ValidSessionID(id string) bool { return a.allow(id) }

func TestBuildSessionIDValidation(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	sesAdapter := customIDCommandAdapter{
		name:  "custom",
		allow: func(id string) bool { return strings.HasPrefix(id, "ses_") },
	}
	permissiveAdapter := customIDCommandAdapter{
		name:  "permissive",
		allow: func(string) bool { return true },
	}

	if spec, err := Build("custom", "ses_abc123", cwd, home, exe, sesAdapter); err != nil {
		t.Fatalf("expected custom ses_ ID to build, got err=%v", err)
	} else if spec.SessionID != "ses_abc123" {
		t.Fatalf("unexpected spec.SessionID = %q", spec.SessionID)
	}

	for _, bad := range []string{"../ses_abc", `ses\abc`, "ses/abc", "ses\x00abc", strings.Repeat("s", 129)} {
		if _, err := Build("permissive", bad, cwd, home, exe, permissiveAdapter); err == nil {
			t.Fatalf("expected safe check to reject %q even when validator allows it", bad)
		} else if !strings.Contains(err.Error(), "原生会话 ID 格式无效") {
			t.Fatalf("unexpected error for %q: %v", bad, err)
		}
	}

	if _, err := Build("codex", "ses_abc123", cwd, home, exe, preflightCommand{}); err == nil {
		t.Fatal("expected adapter without SessionIDValidator to reject non-UUID")
	} else if !strings.Contains(err.Error(), "原生会话 ID 格式无效") {
		t.Fatalf("unexpected error for non-UUID: %v", err)
	}
}
