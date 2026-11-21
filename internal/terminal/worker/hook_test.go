package worker

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	terminal "agentrepo/internal/terminal"
)

func launchSpecForHookTest(t *testing.T) string {
	t.Helper()
	return writeLaunchSpec(t, t.TempDir(), terminal.Spec{
		Key:        strings.Repeat("c3", 16),
		Agent:      "codex",
		SessionID:  testSessionID,
		CWD:        t.TempDir(),
		Home:       t.TempDir(),
		Executable: selfExecutable(t),
		Args:       []string{"-test.run=^TestFakeAgentProcess$"},
	})
}

func postHookPayload(t *testing.T, endpoint terminal.WorkerEndpoint, raw string) int {
	t.Helper()
	request, err := http.NewRequest("POST", "http://"+endpoint.Address+"/hook", bytes.NewReader([]byte(raw)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+endpoint.Token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

func readState(t *testing.T, specPath string) terminal.State {
	t.Helper()
	state, ok := readLaunchState(t, specPath)
	if !ok {
		t.Fatal("state file is missing")
	}
	return state
}

func TestHookEndpointUpdatesActivityAndIdentity(t *testing.T) {
	specPath := launchSpecForHookTest(t)
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	endpoint := readEndpointFile(t, specPath)

	if code := postHookPayload(t, endpoint, `{"hook_event_name":"PreToolUse","tool_name":"Bash"}`); code != http.StatusNoContent {
		t.Fatalf("hook status = %d", code)
	}
	waitForCondition(t, "activity was not persisted", func() bool {
		return readState(t, specPath).Activity == "running_tool"
	})

	if code := postHookPayload(t, endpoint, `{"hook_event_name":"SessionStart","session_id":"native-from-hook","transcript_path":"C:/t/x.jsonl"}`); code != http.StatusNoContent {
		t.Fatalf("hook status = %d", code)
	}
	waitForCondition(t, "identity was not persisted", func() bool {
		state := readState(t, specPath)
		return state.NativeSessionID == "native-from-hook" && state.TranscriptPath == "C:/t/x.jsonl"
	})
}

func TestHookEndpointRejectsUnauthenticatedCallers(t *testing.T) {
	specPath := launchSpecForHookTest(t)
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	endpoint := readEndpointFile(t, specPath)

	request, err := http.NewRequest("POST", "http://"+endpoint.Address+"/hook", strings.NewReader(`{"event":"stop"}`))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d", response.StatusCode)
	}
}

func TestClaudeHookSettingsWiresEveryEventProcessLocally(t *testing.T) {
	settings, err := settingsHookJSON(`"C:\Program Files\AgentRepo\agentrepo.exe"`, "claude")
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(settings), &decoded); err != nil {
		t.Fatalf("settings is not JSON: %v", err)
	}
	want := []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Notification", "Stop"}
	for _, name := range want {
		entries, ok := decoded.Hooks[name]
		if !ok || len(entries) == 0 || len(entries[0].Hooks) == 0 {
			t.Fatalf("%s is not wired: %s", name, settings)
		}
		command := entries[0].Hooks[0]
		if command.Type != "command" || !strings.HasSuffix(command.Command, " __hook claude") || command.Timeout <= 0 {
			t.Fatalf("%s hook = %+v", name, command)
		}
		if !strings.Contains(command.Command, `"C:\Program Files\AgentRepo\agentrepo.exe"`) {
			t.Fatalf("%s executable is not quoted for a shell: %q", name, command.Command)
		}
	}
}

func TestHookInjectionIsProcessScopedOnlyForClaude(t *testing.T) {
	endpoint := terminal.WorkerEndpoint{Address: "127.0.0.1:1", Token: "t"}
	args, env := hookInjection(codex.CLI, endpoint)
	if len(args) != 0 {
		t.Fatalf("codex must not get CLI hook flags: %v", args)
	}
	if !containsEnv(env, "AGENTREPO_HOOK_ADDR=127.0.0.1:1") || !containsEnv(env, "AGENTREPO_HOOK_TOKEN=t") {
		t.Fatalf("env = %v", env)
	}

	args, _ = hookInjection(claude.CLI, endpoint)
	if len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("claude args = %v", args)
	}
	if strings.Contains(args[1], "AGENTREPO_HOOK_TOKEN") {
		t.Fatal("the token must be passed through the environment, not the settings JSON")
	}
}

func containsEnv(env []string, want string) bool {
	for _, value := range env {
		if value == want {
			return true
		}
	}
	return false
}

func TestRunHookIsSilentWithoutCallback(t *testing.T) {
	t.Setenv("AGENTREPO_HOOK_ADDR", "")
	t.Setenv("AGENTREPO_HOOK_TOKEN", "")
	if err := RunHook(nil); err != nil {
		t.Fatalf("RunHook returned %v", err)
	}
}
