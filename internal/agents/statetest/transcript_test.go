package statetest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	transcript "agentrepo/internal/agents/internal/transcript"
	sessions "agentrepo/internal/sessions"
)

func record(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustAdapter(t *testing.T, name string) sessions.TranscriptAdapter {
	t.Helper()
	adapter, ok := transcriptFor(name)
	if !ok {
		t.Fatalf("no adapter registered for %q", name)
	}
	if adapter.Name() != name {
		t.Fatalf("adapter name = %q, want %q", adapter.Name(), name)
	}
	return adapter
}

func TestClaudeDecodeReadableTurns(t *testing.T) {
	adapter := mustAdapter(t, "claude")

	// A plain string is the simplest native content shape.
	messages, warnings := adapter.Decode(record(t, map[string]any{
		"type":      "user",
		"timestamp": "2026-10-28T09:00:01Z",
		"message":   map[string]any{"role": "user", "content": "你好，帮我修一个 bug"},
	}))
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(messages) != 1 || messages[0].Role != "user" || messages[0].Text != "你好，帮我修一个 bug" {
		t.Fatalf("unexpected messages: %+v", messages)
	}
	if messages[0].Time != "2026-10-28T09:00:01Z" {
		t.Fatalf("timestamp not carried over: %+v", messages[0])
	}

	// Rich content: text and tool calls are shown, internal thinking is not.
	messages, warnings = adapter.Decode(record(t, map[string]any{
		"type": "assistant",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "内部推理"},
			map[string]any{"type": "text", "text": "我来看一下。"},
			map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]string{"command": "ls"}},
		}},
	}))
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(messages) != 2 || messages[0].Text != "我来看一下。" || messages[1].Role != "tool" ||
		!strings.Contains(messages[1].Text, "Bash") {
		t.Fatalf("unexpected messages: %+v", messages)
	}

	// Sidechain turns belong to sub-agent conversations and never surface.
	messages, warnings = adapter.Decode(record(t, map[string]any{
		"type":        "user",
		"isSidechain": true,
		"message":     map[string]any{"role": "user", "content": "子代理内部提问"},
	}))
	if len(messages) != 0 || len(warnings) != 0 {
		t.Fatalf("sidechain turn leaked: messages=%+v warnings=%v", messages, warnings)
	}

	// Unknown record types are a classified warning, not silence.
	_, warnings = adapter.Decode(record(t, map[string]any{"type": "mystery-event"}))
	if len(warnings) != 1 || warnings[0].Kind != sessions.Unsupported || !strings.Contains(warnings[0].Detail, "mystery-event") {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
}

func TestCodexDecodeReadableTurns(t *testing.T) {
	adapter := mustAdapter(t, "codex")

	messages, warnings := adapter.Decode(record(t, map[string]any{
		"type":      "response_item",
		"timestamp": "2026-10-28T09:00:01Z",
		"payload": map[string]any{
			"type":    "message",
			"role":    "user",
			"content": []any{map[string]string{"type": "input_text", "text": "修复登录按钮"}},
		},
	}))
	if len(warnings) != 0 || len(messages) != 1 || messages[0].Role != "user" || messages[0].Text != "修复登录按钮" {
		t.Fatalf("messages=%+v warnings=%v", messages, warnings)
	}

	messages, warnings = adapter.Decode(record(t, map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type":      "function_call",
			"name":      "shell",
			"arguments": `{"cmd":"ls"}`,
		},
	}))
	if len(warnings) != 0 || len(messages) != 1 || messages[0].Role != "tool" ||
		!strings.Contains(messages[0].Text, "shell") {
		t.Fatalf("messages=%+v warnings=%v", messages, warnings)
	}

	// A valid record whose payload type is not understood is unsupported.
	_, warnings = adapter.Decode(record(t, map[string]any{
		"type":    "response_item",
		"payload": map[string]any{"type": "mystery_item"},
	}))
	if len(warnings) != 1 || warnings[0].Kind != sessions.Unsupported {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}

	// Malformed JSON is corrupt data, not an unsupported format.
	_, warnings = adapter.Decode([]byte("not json"))
	if len(warnings) != 1 || warnings[0].Kind != sessions.Corrupt {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
}

func TestClaudeMatchOnlyTopLevelProjectTranscripts(t *testing.T) {
	adapter := mustAdapter(t, "claude")
	cases := map[string]bool{
		"D--work-app/33333333-3333-4333-8333-333333333333.jsonl":                         true,
		"c--Users-35009--app/another-session.jsonl":                                      true,
		"D--work-app/33333333-3333-4333-8333-333333333333/subagents/agent-abc.jsonl":     false,
		"D--work-app/33333333-3333-4333-8333-333333333333/subagents/agent-abc.meta.json": false,
		"D--work-app/memory/notes.jsonl":                                                 false,
		"sessions-index.json":                                                            false,
		"D--work-app/nested/33333333-3333-4333-8333-333333333333.jsonl":                  false,
	}
	for rel, want := range cases {
		if got := adapter.Match(rel); got != want {
			t.Errorf("Match(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestResumeArgsPerAgent(t *testing.T) {
	const id = "33333333-3333-4333-8333-333333333333"
	codex, claude := mustAdapter(t, "codex"), mustAdapter(t, "claude")
	if got := strings.Join(codex.ResumeArgs(id), " "); got != "resume "+id {
		t.Errorf("codex resume args = %q", got)
	}
	if got := strings.Join(claude.ResumeArgs(id), " "); got != "--resume "+id {
		t.Errorf("claude resume args = %q", got)
	}
	if len(codex.ResumeArgs("")) != 0 || len(claude.ResumeArgs("")) != 0 {
		t.Error("new sessions must not carry resume arguments")
	}
}

func TestWarningTextDistinguishesKinds(t *testing.T) {
	rec := transcript.NewRecording()
	rec.Unknown("future-event", 2)
	rec.Corrupt(5)
	warnings := rec.Warnings()
	if len(warnings) != 2 {
		t.Fatalf("warnings = %+v", warnings)
	}
	if warnings[0].Kind != sessions.Unsupported || !strings.Contains(warnings[0].Detail, "future-event") ||
		!strings.Contains(warnings[0].Detail, "暂不支持") {
		t.Fatalf("unsupported warning = %+v", warnings[0])
	}
	if warnings[1].Kind != sessions.Corrupt || !strings.Contains(warnings[1].Detail, "损坏") {
		t.Fatalf("corrupt warning = %+v", warnings[1])
	}
}

func TestInspectReportsCorruptRecordShapes(t *testing.T) {
	dir := t.TempDir()
	const id = "33333333-3333-4333-8333-333333333333"

	claudePath := filepath.Join(dir, "claude.jsonl")
	var claude strings.Builder
	for _, line := range []any{
		map[string]any{
			"type": "user", "sessionId": id, "cwd": `D:\work`,
			"message": map[string]any{"role": "user", "content": "有效记录"},
		},
		// A user record whose message is not an object is corrupt data.
		map[string]any{"type": "user", "sessionId": id, "cwd": `D:\work`, "message": "坏消息"},
	} {
		claude.Write(record(t, line))
		claude.WriteByte('\n')
	}
	if err := os.WriteFile(claudePath, []byte(claude.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info, warnings, err := mustAdapter(t, "claude").Inspect(claudePath, int64(claude.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != id {
		t.Fatalf("info.ID = %q", info.ID)
	}
	if len(warnings) != 1 || warnings[0].Kind != sessions.Corrupt || !strings.Contains(warnings[0].Detail, "损坏") {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}

	codexPath := filepath.Join(dir, "codex.jsonl")
	var codex strings.Builder
	for _, line := range []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": `D:\work`}},
		// A response_item payload that is not an object is corrupt data.
		map[string]any{"type": "response_item", "payload": "oops"},
	} {
		codex.Write(record(t, line))
		codex.WriteByte('\n')
	}
	if err := os.WriteFile(codexPath, []byte(codex.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info, warnings, err = mustAdapter(t, "codex").Inspect(codexPath, int64(codex.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != id {
		t.Fatalf("info.ID = %q", info.ID)
	}
	if len(warnings) != 1 || warnings[0].Kind != sessions.Corrupt {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
}

func TestReadLinesKeepsCompleteTailAndDropsTornWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	content := "{\"type\":\"a\"}\n{\"type\":\"b\"}"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// Exact size: the final unterminated record is complete and must be parsed.
	lines, complete, err := transcript.ReadLines(path, int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || complete != 1 {
		t.Fatalf("lines=%d complete=%d", len(lines), complete)
	}
	// A larger reported size means the file continues: the tail is torn.
	lines, complete, err = transcript.ReadLines(path, int64(len(content)+10))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || complete != 1 {
		t.Fatalf("torn tail must be dropped: lines=%d complete=%d", len(lines), complete)
	}
}
