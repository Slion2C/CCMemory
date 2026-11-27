package terminal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

func TestNormalizeAgentEnvKeepsProxyValues(t *testing.T) {
	values, err := NormalizeAgentEnv([]string{
		"HTTPS_PROXY=http://127.0.0.1:7890",
		"NO_PROXY=127.0.0.1,localhost",
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(values) != 2 {
		t.Fatalf("values = %v", values)
	}
}

func TestNormalizeAgentEnvRefusesUnsafeEntries(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"NOT_A_PAIR",
		"=missing-key",
		"AGENTREPO_WORKER_STDIO=1",
		"https_proxy=http://user:secret@127.0.0.1:7890",
		"HTTPS_PROXY=http://127.0.0.1:7890\nINJECTED=1",
		"BAD KEY=value",
	}
	for _, entry := range cases {
		if _, err := NormalizeAgentEnv([]string{entry}); err == nil {
			t.Fatalf("entry %q was accepted", entry)
		}
	}
}

func TestNormalizeAgentEnvLaterDuplicateWins(t *testing.T) {
	values, err := NormalizeAgentEnv([]string{
		"HTTPS_PROXY=http://first:1",
		"https_proxy=http://second:2",
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(values) != 1 || values[0] != "https_proxy=http://second:2" {
		t.Fatalf("values = %v", values)
	}
}

func TestMergeAgentEnvOverridesCaseInsensitively(t *testing.T) {
	base := []string{"PATH=C:\\bin", "HTTPS_PROXY=http://old:1", "KEEP=1"}
	merged := MergeAgentEnv(base, []string{"https_proxy=http://new:2", "ADDED=yes"})
	joined := strings.Join(merged, "|")
	if strings.Contains(joined, "http://old:1") {
		t.Fatalf("stale value survived: %s", joined)
	}
	for _, want := range []string{"https_proxy=http://new:2", "PATH=C:\\bin", "KEEP=1", "ADDED=yes"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %v", want, merged)
		}
	}
	if count := countEnvKey(merged, "HTTPS_PROXY"); count != 1 {
		t.Fatalf("duplicate keys (%d): %v", count, merged)
	}
}

func TestMergeAgentEnvWithoutOverridesReturnsBase(t *testing.T) {
	base := []string{"A=1"}
	if got := MergeAgentEnv(base, nil); len(got) != 1 || got[0] != "A=1" {
		t.Fatalf("got %v", got)
	}
}

func TestLaunchRecordsTheAgentEnvironment(t *testing.T) {
	dir, cwd, home := t.TempDir(), t.TempDir(), t.TempDir()
	m, err := New(dir, preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], _ = os.Executable()
	m.Open = func(string, string) error { return nil }
	m.SnapshotNative = func() ([]sessions.Session, error) { return nil, nil }
	m.AgentEnv = []string{"HTTPS_PROXY=http://127.0.0.1:7890"}

	launch, err := m.Launch("", "codex", "", cwd, home)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "launches", launch.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec Spec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Env) != 1 || spec.Env[0] != "HTTPS_PROXY=http://127.0.0.1:7890" {
		t.Fatalf("recorded env = %v", spec.Env)
	}
}

func TestLaunchRefusesInvalidAgentEnvironment(t *testing.T) {
	dir, cwd, home := t.TempDir(), t.TempDir(), t.TempDir()
	m, err := New(dir, preflightCommand{})
	if err != nil {
		t.Fatal(err)
	}
	m.Executables["codex"], _ = os.Executable()
	m.Open = func(string, string) error { return nil }
	m.SnapshotNative = func() ([]sessions.Session, error) { return nil, nil }
	m.AgentEnv = []string{"AGENTREPO_WORKER_STDIO=1"}

	if _, err := m.Launch("", "codex", "", cwd, home); err == nil {
		t.Fatal("an AgentRepo-owned key must be refused before a launch is recorded")
	}
}

func countEnvKey(values []string, key string) int {
	count := 0
	for _, entry := range values {
		if strings.EqualFold(strings.SplitN(entry, "=", 2)[0], key) {
			count++
		}
	}
	return count
}
