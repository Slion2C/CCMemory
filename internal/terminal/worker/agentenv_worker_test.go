package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	terminal "agentrepo/internal/terminal"
)

// A launch-scoped environment (for example an Agent proxy) must reach the Agent
// process, and must never duplicate the native home variable.
func TestCommandAppliesTheLaunchEnvironment(t *testing.T) {
	home := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := terminal.Spec{
		Agent:      "codex",
		CLI:        codex.CLI,
		SessionID:  "01a1cee4-cc67-7681-984f-24c879c5275a",
		CWD:        t.TempDir(),
		Home:       home,
		Executable: self,
		Env: []string{
			"HTTPS_PROXY=http://127.0.0.1:7890",
			"NO_PROXY=127.0.0.1,localhost,::1",
		},
	}
	cmd, err := Command(spec)
	if err != nil {
		t.Fatalf("command: %v", err)
	}
	joined := strings.Join(cmd.Env, "|")
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:7890", "NO_PROXY=127.0.0.1,localhost,::1", "CODEX_HOME=" + home} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in agent environment", want)
		}
	}
	if strings.Count(joined, "CODEX_HOME=") != 1 {
		t.Fatalf("CODEX_HOME duplicated: %s", joined)
	}
}

// An inherited value from the worker environment must be replaced rather than
// duplicated, whatever its case.
func TestCommandReplacesAnInheritedProxyValue(t *testing.T) {
	t.Setenv("https_proxy", "http://stale:1")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := terminal.Spec{
		Agent:      "claude",
		CLI:        claude.CLI,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: self,
		Env:        []string{"HTTPS_PROXY=http://127.0.0.1:7890"},
	}
	cmd, err := Command(spec)
	if err != nil {
		t.Fatalf("command: %v", err)
	}
	joined := strings.Join(cmd.Env, "|")
	if strings.Contains(joined, "http://stale:1") {
		t.Fatalf("stale value survived: %s", joined)
	}
	if strings.Count(strings.ToLower(joined), "https_proxy=") != 1 {
		t.Fatalf("proxy key duplicated: %s", joined)
	}
	if !strings.Contains(joined, "CLAUDE_CONFIG_DIR="+filepath.Clean(spec.Home)) && !strings.Contains(joined, "CLAUDE_CONFIG_DIR="+spec.Home) {
		t.Fatalf("missing CLAUDE_CONFIG_DIR: %s", joined)
	}
}
