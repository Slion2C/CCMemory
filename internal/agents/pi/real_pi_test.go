package pi

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

// TestRealPiVersionAndHelp is the opt-in probe against the installed binary.
// It never runs a model turn and isolates the config directory.
func TestRealPiVersionAndHelp(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_PI") != "1" {
		t.Skip("set AGENTREPO_REAL_PI=1 to probe the real pi binary")
	}
	bin, err := exec.LookPath(Agent)
	if err != nil {
		t.Fatalf("pi is not on PATH: %v", err)
	}
	env := append(os.Environ(), "PI_CODING_AGENT_DIR="+t.TempDir())

	versionCmd := exec.Command(bin, "--version")
	versionCmd.Env = env
	out, err := versionCmd.Output()
	if err != nil {
		t.Fatalf("pi --version: %v", err)
	}
	version, ok := (State{}).ParseVersion(string(out))
	if !ok {
		t.Fatalf("cannot parse version %q", strings.TrimSpace(string(out)))
	}
	if !versionInSupportedRange(version) {
		t.Fatalf("pi version %s is outside the supported range", version)
	}

	helpCmd := exec.Command(bin, "--help")
	helpCmd.Env = env
	help, err := helpCmd.Output()
	if err != nil {
		t.Fatalf("pi --help: %v", err)
	}
	for _, flag := range []string{"--session-id", "--session", "--print", "auth"} {
		if !strings.Contains(string(help), flag) {
			t.Fatalf("pi --help no longer mentions %q", flag)
		}
	}
}

func versionInSupportedRange(v agentstate.Version) bool {
	state := State{}
	minVersion, maxVersion := state.VersionRange()
	return v.Compare(minVersion) >= 0 && v.Compare(maxVersion) < 0
}

// TestRealPiSessionFile validates the adapter against a session written by a
// real pi binary. Set AGENTREPO_PI_SESSION_FILE to that JSONL path.
func TestRealPiSessionFile(t *testing.T) {
	path := os.Getenv("AGENTREPO_PI_SESSION_FILE")
	if path == "" {
		t.Skip("set AGENTREPO_PI_SESSION_FILE to a real pi session JSONL")
	}
	header, err := ReadHeader(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(filepath.Dir(path)); got != EncodeSessionDir(header.CWD) {
		t.Fatalf("session dir %q != EncodeSessionDir(%q) = %q", got, header.CWD, EncodeSessionDir(header.CWD))
	}
	info, warnings, err := (Transcript{}).Inspect(path, fileSize(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 || info.ID != header.ID || info.CWD != header.CWD || info.Title == "" {
		t.Fatalf("inspect = %+v warnings=%v", info, warnings)
	}
	lines := readLines(t, path)
	var users, assistants []string
	for _, line := range lines {
		messages, _ := (Transcript{}).Decode(line)
		for _, message := range messages {
			switch message.Role {
			case "user":
				users = append(users, message.Text)
			case "assistant":
				if message.Text != "" {
					assistants = append(assistants, message.Text)
				}
			}
		}
	}
	if len(users) == 0 || users[0] == "" || len(assistants) == 0 {
		t.Fatalf("decoded users=%v assistants=%v", users, assistants)
	}
	if !TurnEnded(lines[len(lines)-1]) {
		t.Fatal("last assistant message did not end the turn")
	}

	// The same real file must round-trip through the native state engine.
	home := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	session := sessions.Session{
		Key: sessions.Key(Agent, header.ID), ID: header.ID, Agent: Agent,
		CWD: header.CWD, File: path, Home: home,
	}
	engine := agentstate.New(State{})
	cas := newFakeCAS(t)
	result, err := engine.Export(t.Context(), session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := engine.Stage(t.Context(), result.Manifest, "", cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	targetCWD := filepath.Join(t.TempDir(), "target")
	if err := os.MkdirAll(targetCWD, 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := engine.PlanRestore(result.Manifest, staged, agentstate.Target{
		Home: t.TempDir(), CWD: targetCWD, OS: runtime.GOOS,
		AgentVersion: "1.1.0", AuthReady: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(plan.Target.Home, "sessions", EncodeSessionDir(targetCWD), filepath.Base(path))
	restoredHeader, err := ReadHeader(restored)
	if err != nil || restoredHeader.CWD != targetCWD || restoredHeader.ID != header.ID {
		t.Fatalf("restored header = %+v, %v", restoredHeader, err)
	}
}
