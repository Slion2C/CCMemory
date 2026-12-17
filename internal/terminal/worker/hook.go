package worker

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	command "agentrepo/internal/agents/command"
	"agentrepo/internal/protocol/hook"
	terminal "agentrepo/internal/terminal"
)

// readPathNote reads the launch-scoped note a Runner writes into a managed
// home after a cross-Runner restore. A missing or unreadable note is ignored:
// extra context must never block a launch.
func readPathNote(home string) string {
	home = strings.TrimSpace(home)
	if home == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(home, terminal.PathNoteFileName))
	if err != nil {
		return ""
	}
	if len(raw) > hookPathNoteLimit {
		raw = raw[:hookPathNoteLimit]
	}
	return strings.TrimSpace(string(raw))
}

// Hook injection is launch-scoped: the worker tells the Agent it starts how to
// call back, and nothing is written to a global Agent configuration.
const (
	// hookStdinLimit bounds one native hook payload. Both CLIs send far less.
	hookStdinLimit = 64 << 10
	// hookPostTimeout bounds the reporter. A hook must never stall the Agent,
	// so an unreachable worker is dropped instead of retried.
	hookPostTimeout = 2 * time.Second
	// hookEnv* name the callback the injected hook command uses. The token is
	// the least-privilege hook token: the Agent already runs as this user with
	// this worker's PTY, but that must not hand it the control-plane credential
	// (input injection, checkpoint gating, terminal read). This token only
	// authorizes POST /hook on the loopback channel.
	hookEnvAddress = "AGENTREPO_HOOK_ADDR"
	hookEnvToken   = "AGENTREPO_HOOK_TOKEN"
	// hookEnvPathNote carries the Runner's source→target working-directory note
	// for a restored session. Only SessionStart turns it into Agent context.
	hookEnvPathNote = "AGENTREPO_PATH_NOTE"
	// hookPathNoteLimit bounds the note echoed back as hook context.
	hookPathNoteLimit = 8 << 10
)

// RunHook is the `agentrepo __hook` entry the injected Agent hooks call. It
// reads one native payload from stdin, normalizes it and posts it to the worker
// that owns this launch.
//
// It never fails the Agent: a missing endpoint, an unreachable worker, a
// malformed payload or a timeout all return nil. Stdout stays empty except for
// SessionStart, where the worker's path note is deliberately returned as
// Claude's hookSpecificOutput.additionalContext (this is the only hook event
// whose stdout would otherwise be unused).
func RunHook(args []string) error {
	address, token := os.Getenv(hookEnvAddress), os.Getenv(hookEnvToken)
	if address == "" || token == "" {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, hookStdinLimit))
	if err != nil || len(raw) == 0 {
		return nil
	}
	payload, ok := hook.FromAgentPayload(raw)
	if !ok {
		return nil
	}
	if payload.Event == hook.EventSessionStart {
		writeSessionStartContext(os.Getenv(hookEnvPathNote))
	}
	return postHook(address, token, payload)
}

// writeSessionStartContext turns a restored session's source→target path note
// into Claude session context. --resume ignores --append-system-prompt, but a
// SessionStart hook's additionalContext is merged into the resumed context, so
// the model learns where the historical absolute paths actually point.
func writeSessionStartContext(note string) {
	if encoded := sessionStartContext(note); encoded != "" {
		_, _ = io.WriteString(os.Stdout, encoded)
	}
}

func sessionStartContext(note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return ""
	}
	if len(note) > hookPathNoteLimit {
		note = note[:hookPathNoteLimit]
	}
	out := struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}{}
	out.HookSpecificOutput.HookEventName = "SessionStart"
	out.HookSpecificOutput.AdditionalContext = note
	raw, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(raw) + "\n"
}

// postHook sends one normalized payload to the worker's loopback channel.
func postHook(address, token string, payload hook.Payload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookPostTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/hook", bytes.NewReader(body))
	if err != nil {
		return nil
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: hookPostTimeout}
	response, err := client.Do(request)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	return nil
}

// hookHandler accepts one normalized event from the injected reporter.
func hookHandler(token string, onHook func(hook.Payload)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || !constantTimeMatch(r.Header.Get("Authorization"), "Bearer "+token) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, hookStdinLimit))
		if err != nil {
			http.Error(w, "invalid hook payload", http.StatusBadRequest)
			return
		}
		var payload hook.Payload
		if json.Unmarshal(raw, &payload) != nil {
			http.Error(w, "invalid hook payload", http.StatusBadRequest)
			return
		}
		if payload.Event == "" {
			// Accept a native Agent payload too, so the endpoint is usable
			// directly by an Agent configuration the user writes by hand.
			normalized, ok := hook.FromAgentPayload(raw)
			if !ok {
				http.Error(w, "missing event", http.StatusBadRequest)
				return
			}
			payload = normalized
		}
		onHook(payload)
		w.WriteHeader(http.StatusNoContent)
	}
}

// hookInjection returns the argv and environment additions that make the Agent
// report its hook events to this worker.
//
// The injected credential is the hook token, never the control token: the Agent
// (and any command or prompt it runs) can report hook events, but it cannot
// call /input, /checkpoint-gate, /pause or read /terminal.
//
// The CLI descriptor names the injection style. Claude accepts a JSON settings
// string on the command line, so the whole configuration is process-scoped.
// An Agent without a process-scoped style (Codex reads hooks only from its
// config directory) is left uninjected rather than editing a user's global
// configuration; transcript-derived activity still applies there.
func hookInjection(
	cli command.CLI,
	address, hookToken, pathNote string,
) (args, env []string) {
	env = []string{
		hookEnvAddress + "=" + address,
		hookEnvToken + "=" + hookToken,
	}
	if cli.Hooks != command.HookSettingsJSON {
		return nil, env
	}
	if note := strings.TrimSpace(pathNote); note != "" {
		env = append(env, hookEnvPathNote+"="+note)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, env
	}
	settings, err := settingsHookJSON(quoteCommand(self), cli.Name)
	if err != nil {
		return nil, env
	}
	return []string{"--settings", settings}, env
}

// settingsHookJSON builds the minimal settings object that wires the six events
// the chat view needs. Every hook is a short-lived reporter command.
func settingsHookJSON(command, agent string) (string, error) {
	entry := func() []map[string]any {
		return []map[string]any{{"hooks": []map[string]any{{
			"type":    "command",
			"command": command + " __hook " + agent,
			"timeout": 5,
		}}}}
	}
	settings := map[string]any{
		"hooks": map[string]any{
			"SessionStart":     entry(),
			"UserPromptSubmit": entry(),
			"PreToolUse":       entry(),
			"PostToolUse":      entry(),
			"Notification":     entry(),
			"Stop":             entry(),
		},
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("无法生成 Hook 设置：%w", err)
	}
	return string(raw), nil
}

// quoteCommand wraps one executable path so a shell hook command works on a
// path that contains spaces.
func quoteCommand(path string) string {
	if strings.ContainsAny(path, " \t") && !strings.HasPrefix(path, `"`) {
		return `"` + path + `"`
	}
	return path
}

// constantTimeMatch compares the bearer header without leaking length or
// content through timing.
func constantTimeMatch(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
