package pi

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	sessions "agentrepo/internal/sessions"
)

const testSessionID = "0194b4d2-8c7a-7b30-9f11-123456789abc"

func jsonLine(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func sessionFixture(t *testing.T, cwd, title string) (string, string) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", EncodeSessionDir(cwd))
	path := filepath.Join(dir, "2026-01-02T03-04-05-006Z_"+testSessionID+".jsonl")
	lines := [][]byte{
		jsonLine(t, map[string]any{"type": "session", "version": 3, "id": testSessionID, "timestamp": "2026-01-02T03:04:05.006Z", "cwd": cwd}),
		jsonLine(t, map[string]any{"type": "message", "id": "a1", "parentId": nil, "timestamp": "2026-01-02T03:04:05.006Z", "message": map[string]any{"role": "system", "content": "", "sections": map[string]string{"preamble": "prompt"}, "timestamp": 1}}),
		jsonLine(t, map[string]any{"type": "message", "id": "a2", "parentId": "a1", "timestamp": "2026-01-02T03:04:06.006Z", "message": map[string]any{"role": "user", "content": "fix the parser bug", "timestamp": 2}}),
		jsonLine(t, map[string]any{"type": "message", "id": "a3", "parentId": "a2", "timestamp": "2026-01-02T03:04:07.006Z", "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "reading"},
			map[string]any{"type": "toolCall", "id": "call-1", "name": "read", "arguments": map[string]any{"path": "parser.go"}},
		}, "stopReason": "toolUse", "timestamp": 3}}),
		jsonLine(t, map[string]any{"type": "message", "id": "a4", "parentId": "a3", "timestamp": "2026-01-02T03:04:08.006Z", "message": map[string]any{"role": "toolResult", "toolCallId": "call-1", "toolName": "read", "content": []any{map[string]any{"type": "text", "text": "package parser"}}, "isError": false, "timestamp": 4}}),
		jsonLine(t, map[string]any{"type": "message", "id": "a5", "parentId": "a4", "timestamp": "2026-01-02T03:04:09.006Z", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "fixed"}}, "stopReason": "stop", "timestamp": 5}}),
		jsonLine(t, map[string]any{"type": "session_info", "id": "a6", "parentId": "a5", "timestamp": "2026-01-02T03:04:10.006Z", "name": title}),
	}
	if err := writeLines(path, lines); err != nil {
		t.Fatal(err)
	}
	return home, path
}

func writeLines(path string, lines [][]byte) error {
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	var body strings.Builder
	for _, line := range lines {
		body.Write(line)
		body.WriteByte('\n')
	}
	return writeFile(path, []byte(body.String()))
}

func TestInspectDerivesIdentityCWDAndTitle(t *testing.T) {
	cwd := filepath.Join(t.TempDir(), "project")
	home, path := sessionFixture(t, cwd, "Parser fix")
	info, warnings, err := (Transcript{}).Inspect(path, fileSize(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	if info.ID != testSessionID || info.CWD != cwd || info.Title != "Parser fix" {
		t.Fatalf("info = %+v", info)
	}
	if !(Transcript{}).Match(filepath.Join(EncodeSessionDir(cwd), filepath.Base(path))) {
		t.Fatal("Match rejected a native session path")
	}
	if (Transcript{}).Match(filepath.Join("nested", EncodeSessionDir(cwd), filepath.Base(path))) {
		t.Fatal("Match accepted a nested path")
	}

	// Without a session_info name the first genuine prompt is the title.
	nameOnly := filepath.Join(home, "sessions", EncodeSessionDir(cwd), "renamed.jsonl")
	lines := [][]byte{
		jsonLine(t, map[string]any{"type": "session", "version": 3, "id": testSessionID, "cwd": cwd}),
		jsonLine(t, map[string]any{"type": "message", "id": "b1", "parentId": nil, "timestamp": "2026-01-02T03:04:05.006Z", "message": map[string]any{"role": "user", "content": "summarize the diff", "timestamp": 2}}),
	}
	if err := writeLines(nameOnly, lines); err != nil {
		t.Fatal(err)
	}
	info, _, err = (Transcript{}).Inspect(nameOnly, fileSize(t, nameOnly))
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "summarize the diff" {
		t.Fatalf("heuristic title = %q", info.Title)
	}
}

func TestDecodeMapsPiMessages(t *testing.T) {
	cwd := filepath.Join(t.TempDir(), "project")
	_, path := sessionFixture(t, cwd, "Parser fix")
	lines := readLines(t, path)

	decoded := map[string][]sessions.Message{}
	for _, line := range lines {
		messages, warnings := (Transcript{}).Decode(line)
		if len(warnings) != 0 {
			t.Fatalf("warnings for %s: %v", line, warnings)
		}
		var entry struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(line, &entry)
		if entry.ID != "" {
			decoded[entry.ID] = messages
		}
	}
	if got := decoded["a1"]; len(got) != 0 {
		t.Fatalf("system message decoded as %v", got)
	}
	if got := decoded["a2"]; len(got) != 1 || got[0].Role != "user" || got[0].Text != "fix the parser bug" {
		t.Fatalf("user = %+v", got)
	}
	assistant := decoded["a3"]
	if len(assistant) != 2 || assistant[0].Text != "reading" || assistant[1].Meta == nil || assistant[1].Meta.CallID != "call-1" {
		t.Fatalf("assistant = %+v", assistant)
	}
	toolResult := decoded["a4"]
	if len(toolResult) != 1 || toolResult[0].Role != "tool" || toolResult[0].Meta == nil || toolResult[0].Meta.CallID != "call-1" {
		t.Fatalf("tool result = %+v", toolResult)
	}
	if got := decoded["a5"]; len(got) != 1 || got[0].Text != "fixed" {
		t.Fatalf("final assistant = %+v", got)
	}
}

func TestDecodeSurfacesAssistantError(t *testing.T) {
	line := jsonLine(t, map[string]any{
		"type": "message", "id": "err", "parentId": "a2", "timestamp": "2026-01-02T03:04:07.006Z",
		"message": map[string]any{
			"role": "assistant", "content": []any{}, "stopReason": "error",
			"errorMessage": "401 authentication_error", "timestamp": 3,
		},
	})
	messages, warnings := (Transcript{}).Decode(line)
	if len(warnings) != 0 || len(messages) != 1 || messages[0].Role != "assistant" || messages[0].Text != "401 authentication_error" {
		t.Fatalf("decoded = %+v warnings=%v", messages, warnings)
	}
}

func TestTurnEndedAndDerivedState(t *testing.T) {
	cwd := filepath.Join(t.TempDir(), "project")
	_, path := sessionFixture(t, cwd, "")
	lines := readLines(t, path)
	if !TurnEnded(lines[len(lines)-2]) {
		t.Fatal("final stop message did not end the turn")
	}
	if TurnEnded(lines[3]) {
		t.Fatal("toolUse message ended the turn")
	}
	if got := DeriveTurnState(lines[len(lines)-2]); got != sessions.TurnIdle {
		t.Fatalf("state after stop = %q", got)
	}
	if got := DeriveTurnState(lines[2]); got != sessions.TurnThinking {
		t.Fatalf("state after user = %q", got)
	}
	if got := DeriveTurnState(lines[3]); got != sessions.TurnRunningTool {
		t.Fatalf("state after toolUse = %q", got)
	}
}

func TestSessionIDsAndResumeArgs(t *testing.T) {
	for _, id := range []string{testSessionID, "build-2026_01.02", "a"} {
		if !ValidSessionID(id) {
			t.Fatalf("ValidSessionID(%q) = false", id)
		}
	}
	for _, id := range []string{"", "-leading", "trailing-", "has/slash", "dot..dot", "中文"} {
		if ValidSessionID(id) {
			t.Fatalf("ValidSessionID(%q) = true", id)
		}
	}
	if got := (Transcript{}).ResumeArgs(""); len(got) != 0 {
		t.Fatalf("ResumeArgs(\"\") = %v", got)
	}
	if got := (Transcript{}).ResumeArgs(testSessionID); len(got) != 2 || got[0] != "--session-id" || got[1] != testSessionID {
		t.Fatalf("ResumeArgs = %v", got)
	}
	id, err := NewSessionID()
	if err != nil || !ValidSessionID(id) {
		t.Fatalf("NewSessionID = %q, %v", id, err)
	}
}

func TestFindSessionFileUsesHeaderIdentity(t *testing.T) {
	cwd := filepath.Join(t.TempDir(), "project")
	home, path := sessionFixture(t, cwd, "")
	renamed := filepath.Join(filepath.Dir(path), "renamed.jsonl")
	if err := renameFile(path, renamed); err != nil {
		t.Fatal(err)
	}
	found, err := FindSessionFile(home, testSessionID)
	if err != nil || found != renamed {
		t.Fatalf("FindSessionFile = %q, %v; want %q", found, err, renamed)
	}
	if _, err := FindSessionFile(home, "00000000-0000-4000-8000-000000000000"); err == nil {
		t.Fatal("missing session was found")
	}
}
