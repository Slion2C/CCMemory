package worker

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	terminal "agentrepo/internal/terminal"
)

// fakeHookTokenPathEnv is a test-only channel: the fake Agent writes the hook
// token it received into this file so the test can exercise both credentials
// without the worker publishing the hook token anywhere.
const fakeHookTokenPathEnv = "AGENTREPO_FAKE_HOOK_TOKEN_FILE"

// hookTokenPath points the fake Agent at a token file and returns its path.
func hookTokenPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook-token")
	t.Setenv(fakeHookTokenPathEnv, path)
	return path
}

func readHookToken(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("fake Agent never wrote its hook token: %v", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		t.Fatal("fake Agent wrote an empty hook token")
	}
	return token
}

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

func postHookPayload(t *testing.T, address, token, raw string) int {
	t.Helper()
	request, err := http.NewRequest("POST", "http://"+address+"/hook", bytes.NewReader([]byte(raw)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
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
	tokenPath := hookTokenPath(t)
	specPath := launchSpecForHookTest(t)
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	endpoint := readEndpointFile(t, specPath)
	hookToken := readHookToken(t, tokenPath)

	if code := postHookPayload(t, endpoint.Address, hookToken, `{"hook_event_name":"PreToolUse","tool_name":"Bash"}`); code != http.StatusNoContent {
		t.Fatalf("hook status = %d", code)
	}
	waitForCondition(t, "activity was not persisted", func() bool {
		return readState(t, specPath).Activity == "running_tool"
	})

	if code := postHookPayload(t, endpoint.Address, hookToken, `{"hook_event_name":"SessionStart","session_id":"native-from-hook","transcript_path":"C:/t/x.jsonl"}`); code != http.StatusNoContent {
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
	args, env := hookInjection(codex.CLI, "127.0.0.1:1", "hook-secret", "")
	if len(args) != 0 {
		t.Fatalf("codex must not get CLI hook flags: %v", args)
	}
	if !containsEnv(env, "AGENTREPO_HOOK_ADDR=127.0.0.1:1") || !containsEnv(env, "AGENTREPO_HOOK_TOKEN=hook-secret") {
		t.Fatalf("env = %v", env)
	}

	args, _ = hookInjection(claude.CLI, "127.0.0.1:1", "hook-secret", "")
	if len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("claude args = %v", args)
	}
	if strings.Contains(args[1], "AGENTREPO_HOOK_TOKEN") {
		t.Fatal("the token must be passed through the environment, not the settings JSON")
	}
}

// TestWorkerSeparatesControlAndHookTokens is the P0-1 process seam: the Agent's
// minimum-privilege hook token reaches only POST /hook, while the control token
// published in the endpoint file still drives /input and friends. A leaked
// Agent environment therefore cannot type into its own PTY, hold the checkpoint
// gate or read the terminal.
func TestWorkerSeparatesControlAndHookTokens(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	tokenPath := hookTokenPath(t)
	specPath := launchSpecForHookTest(t)
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	endpoint := readEndpointFile(t, specPath)
	hookToken := readHookToken(t, tokenPath)
	if endpoint.Token == hookToken {
		t.Fatal("control and hook tokens must be independent")
	}

	request := func(method, path, token string, body []byte) int {
		t.Helper()
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, "http://"+endpoint.Address+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// /hook is the hook token's only route.
	if code := request(http.MethodPost, "/hook", hookToken, []byte(`{"event":"stop"}`)); code != http.StatusNoContent {
		t.Fatalf("hook token was rejected by /hook: %d", code)
	}
	if code := request(http.MethodPost, "/hook", endpoint.Token, []byte(`{"event":"stop"}`)); code != http.StatusForbidden {
		t.Fatalf("control token reached /hook: %d", code)
	}

	// The Agent-visible token cannot touch the control plane.
	inputBody := []byte(`{"id":"split-one","text":"split\r","managed":true}`)
	for _, control := range []struct {
		method, path string
		body         []byte
	}{
		{http.MethodPost, "/input", inputBody},
		{http.MethodPost, "/checkpoint-gate", nil},
		{http.MethodPost, "/pause", nil},
		{http.MethodGet, "/terminal", nil},
	} {
		if code := request(control.method, control.path, hookToken, control.body); code != http.StatusForbidden {
			t.Fatalf("hook token reached %s: %d", control.path, code)
		}
	}

	// The control token still works, and nothing leaked from the rejected call.
	if code := request(http.MethodPost, "/input", endpoint.Token, inputBody); code != http.StatusNoContent {
		t.Fatalf("control token rejected by /input: %d", code)
	}
	waitForOutput(t, out, "ECHO:split")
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

func TestSessionStartContextCarriesTheRunnerPathNote(t *testing.T) {
	encoded := sessionStartContext(
		"这个会话由 AgentRepo 从另一个 Runner 恢复。\n源工作目录：E:\\src\n当前工作目录：E:\\dst",
	)
	if encoded == "" {
		t.Fatal("session start context is empty")
	}
	var decoded struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		t.Fatalf("context is not JSON: %v", err)
	}
	if decoded.HookSpecificOutput.HookEventName != "SessionStart" ||
		!strings.Contains(decoded.HookSpecificOutput.AdditionalContext, `E:\dst`) {
		t.Fatalf("context = %+v", decoded)
	}
	if got := sessionStartContext("   "); got != "" {
		t.Fatalf("empty note produced context: %q", got)
	}
}

func TestSessionStartContextIsBounded(t *testing.T) {
	encoded := sessionStartContext(strings.Repeat("x", hookPathNoteLimit*2))
	var decoded struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.HookSpecificOutput.AdditionalContext) > hookPathNoteLimit {
		t.Fatalf("context length = %d, want <= %d",
			len(decoded.HookSpecificOutput.AdditionalContext), hookPathNoteLimit)
	}
}

func TestReadPathNoteReadsTheManagedSidecar(t *testing.T) {
	home := t.TempDir()
	if got := readPathNote(home); got != "" {
		t.Fatalf("missing note = %q", got)
	}
	path := filepath.Join(home, terminal.PathNoteFileName)
	if err := os.WriteFile(path, []byte("  源 → 目标  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readPathNote(home); got != "源 → 目标" {
		t.Fatalf("note = %q", got)
	}
	if got := readPathNote(""); got != "" {
		t.Fatalf("empty home = %q", got)
	}
}
