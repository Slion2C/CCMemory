package statetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	codex "agentrepo/internal/agents/codex"
)

func TestCodexProbeTargetUsesCodexHomeAndLoginStatus(t *testing.T) {
	source := strings.NewReplacer(
		"CLAUDE_CONFIG_DIR", "CODEX_HOME",
		`"auth status"`, `"login status"`,
		`{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`, "Logged in using ChatGPT",
	).Replace(fakeClaudeSource)
	bin := buildProbeCLI(t, source)
	t.Setenv("FAKE_VERSION", "codex-cli 0.166.0")
	t.Setenv("CODEX_HOME", "wrong-home")
	home := t.TempDir()
	marker := filepath.Join(t.TempDir(), "home-marker")
	t.Setenv("FAKE_ENV_MARKER", marker)
	target, err := testStateEngine().ProbeTargetFor(context.Background(), codex.CodexAgent, bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if !target.AuthReady || target.AuthMethod != "chatgpt" || target.AgentVersion != "0.166.0" || readTestFile(t, marker) != home {
		t.Fatalf("probe: %+v", target)
	}
	for _, mode := range []string{"out", "bad", "exit"} {
		t.Setenv("FAKE_AUTH", mode)
		target, err := testStateEngine().ProbeTargetFor(context.Background(), codex.CodexAgent, bin, home)
		if err != nil || target.AuthReady || target.AuthDetail == "" {
			t.Fatalf("%s: %+v %v", mode, target, err)
		}
	}
	t.Setenv("FAKE_AUTH", "")
	t.Setenv("FAKE_VERSION", "codex-cli 0.168.0")
	authMarker := filepath.Join(t.TempDir(), "auth-marker")
	t.Setenv("FAKE_AUTH_MARKER", authMarker)
	target, err = testStateEngine().ProbeTargetFor(context.Background(), codex.CodexAgent, bin, home)
	if err != nil || target.AuthReady {
		t.Fatalf("unsupported version: %+v %v", target, err)
	}
	if _, err := os.Stat(authMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("auth ran for unsupported CLI: %v", err)
	}
}

func TestCodexAuthAndVersionParsing(t *testing.T) {
	a := codex.State{}
	for _, text := range []string{"Logged in using an API key - sk-masked", "Logged in using an API key", "Logged in using ChatGPT"} {
		status, err := a.ParseAuth(text)
		if err != nil || !status.Ready || strings.Contains(status.Detail, "sk-") {
			t.Fatalf("auth: %+v %v", status, err)
		}
	}
	status, _ := a.ParseAuth("unexpected private-token")
	if status.Ready || strings.Contains(status.Detail, "private-token") {
		t.Fatalf("unknown output: %+v", status)
	}
	for _, text := range []string{
		"0.163.0-alpha.10.2", "0.163.0-alpha.11", "0.165.0-alpha.1.2", "0.166.0-alpha.5.1",
		"codex-cli 0.166.0", "WARNING: helper aliases unavailable\ncodex-cli 0.166.0",
	} {
		if _, ok := a.ParseVersion(text); !ok {
			t.Fatalf("registered version rejected: %s", text)
		}
	}
	// An unlisted prerelease of a supported base is still refused: the format is not
	// inferred from the numeric prefix.
	for _, text := range []string{"0.166.0-alpha.unknown", "0.165.0-alpha.9.9", "warning 0.166.0", "0.166.0 trailing text"} {
		if _, ok := a.ParseVersion(text); ok {
			t.Fatalf("unverified version accepted: %s", text)
		}
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	home, err := a.ResolveHome("")
	if err != nil || home != os.Getenv("CODEX_HOME") {
		t.Fatalf("home: %s %v", home, err)
	}
	if home, err := a.ResolveHome("explicit-home"); err != nil || home != "explicit-home" {
		t.Fatalf("override: %s %v", home, err)
	}
}
