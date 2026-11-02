package sessionfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sessions "agentrepo/internal/sessions"
)

func jsonMarshal(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

// writeRaw transcript writes exact bytes so tests can cover truncated writes,
// malformed records and oversized lines.
func writeRaw(t *testing.T, home, rel string, data string) string {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func messageTexts(history sessions.History) []string {
	out := make([]string, 0, len(history.Messages))
	for _, message := range history.Messages {
		out = append(out, message.Text)
	}
	return out
}

func historyContains(history sessions.History, want string) bool {
	for _, text := range messageTexts(history) {
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}

func joinedWarnings(history sessions.History) string {
	return strings.Join(history.Warnings, "\n")
}

// TestHistoryPagingIsCompleteAndOrdered walks a several-hundred-record session
// backwards page by page and asserts that every record is returned exactly
// once, in chronological order, and that the native file is never modified.
func TestHistoryPagingIsCompleteAndOrdered(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	const records = 300

	lines := []any{codexMeta(codexID, work)}
	for i := 0; i < records; i++ {
		// Each record is several KiB, so the session spans many 2 MiB pages.
		lines = append(lines, codexMessage("user", fmt.Sprintf("消息 %03d %s", i, strings.Repeat("x", 8000))))
	}
	path := writeCodexSession(t, home, "sessions/2026/10/28/long.jsonl", codexID, work, lines...)
	beforeHash := sha256File(t, path)

	session := sessions.Session{Agent: "codex", File: path}

	var collected []string
	var pageBefore int64
	pages := 0
	for {
		history, err := readHistoryForTest(session, pageBefore)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if history.Messages == nil || history.Warnings == nil {
			t.Fatalf("page %d: messages and warnings must encode as arrays: %+v", pages, history)
		}
		texts := messageTexts(history)
		// Prepend the older page so the final slice is chronological.
		collected = append(texts, collected...)
		pages++
		if !history.HasMore {
			if history.Before != 0 {
				t.Fatalf("last page must report cursor 0, got %d", history.Before)
			}
			break
		}
		if history.Before <= 0 {
			t.Fatalf("page %d: hasMore with cursor %d", pages, history.Before)
		}
		if pageBefore != 0 && history.Before >= pageBefore {
			t.Fatalf("page %d: cursor did not move backwards: %d -> %d", pages, pageBefore, history.Before)
		}
		pageBefore = history.Before
		if pages > 20 {
			t.Fatal("pagination made no progress")
		}
	}

	if pages < 2 {
		t.Fatalf("test session must need multiple pages, got %d", pages)
	}
	if len(collected) != records {
		t.Fatalf("want %d messages across pages, got %d", records, len(collected))
	}
	seen := map[string]bool{}
	for i, text := range collected {
		if seen[text] {
			t.Fatalf("message %d was returned by two pages: %q", i, text)
		}
		seen[text] = true
		if want := fmt.Sprintf("消息 %03d", i); !strings.HasPrefix(text, want) {
			t.Fatalf("message %d out of order: %q", i, text)
		}
	}

	if afterHash := sha256File(t, path); afterHash != beforeHash {
		t.Fatal("reading history changed native transcript bytes")
	}
}

func TestHistoryShowsTextAndToolsButNotThinking(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	codexPath := writeCodexSession(t, home, "sessions/2026/10/28/readable.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "用户提问"),
		map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type":    "reasoning",
				"content": []any{map[string]string{"type": "reasoning_text", "text": "内部推理不应出现"}},
			},
		},
		map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type":      "function_call",
				"name":      "shell",
				"arguments": `{"cmd":"dir"}`,
			},
		},
		map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type":   "function_call_output",
				"output": "工具输出内容",
			},
		},
		codexMessage("assistant", "最终回答"),
	)
	codexHash := sha256File(t, codexPath)
	codexSession := sessions.Session{Agent: "codex", File: codexPath}
	history, err := readHistoryForTest(codexSession, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !historyContains(history, "用户提问") || !historyContains(history, "最终回答") {
		t.Fatalf("user/assistant text missing: %+v", history.Messages)
	}
	if !historyContains(history, "工具输出内容") || !historyContains(history, "shell") {
		t.Fatalf("tool records missing: %+v", history.Messages)
	}
	if historyContains(history, "内部推理不应出现") {
		t.Fatalf("internal reasoning leaked into history: %+v", history.Messages)
	}
	for _, message := range history.Messages {
		if message.Role != "user" && message.Role != "assistant" && message.Role != "tool" {
			t.Fatalf("unexpected role %q", message.Role)
		}
	}
	if after := sha256File(t, codexPath); after != codexHash {
		t.Fatal("reading codex history changed native bytes")
	}

	claudeHome := t.TempDir()
	sidechain := claudeUser(claudeID, work, "子代理内部回合")
	sidechain["isSidechain"] = true
	claudePath := writeClaudeSession(t, claudeHome, "projects/D--work-app/"+claudeID+".jsonl",
		claudeID, work,
		claudeUser(claudeID, work, "Claude 用户问题"),
		map[string]any{
			"type":        "assistant",
			"sessionId":   claudeID,
			"cwd":         work,
			"isSidechain": false,
			"timestamp":   "2026-10-28T09:00:02Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]string{"type": "text", "text": "Claude 回答"},
					map[string]string{"type": "thinking", "thinking": "Claude 内部思考"},
					map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]string{"command": "ls"}},
				},
			},
		},
		sidechain,
	)
	claudeHash := sha256File(t, claudePath)
	claudeHistory, err := readHistoryForTest(sessions.Session{Agent: "claude", File: claudePath}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !historyContains(claudeHistory, "Claude 用户问题") || !historyContains(claudeHistory, "Claude 回答") {
		t.Fatalf("claude text missing: %+v", claudeHistory.Messages)
	}
	if !historyContains(claudeHistory, "Bash") {
		t.Fatalf("claude tool record missing: %+v", claudeHistory.Messages)
	}
	if historyContains(claudeHistory, "Claude 内部思考") {
		t.Fatalf("claude thinking leaked into history: %+v", claudeHistory.Messages)
	}
	if historyContains(claudeHistory, "子代理内部回合") {
		t.Fatalf("sidechain turn leaked into history: %+v", claudeHistory.Messages)
	}
	if after := sha256File(t, claudePath); after != claudeHash {
		t.Fatal("reading claude history changed native bytes")
	}
}

func TestHistoryWarnsOnCorruptAndUnsupportedWithoutDroppingRecords(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	meta, err := jsonMarshal(codexMeta(codexID, work))
	if err != nil {
		t.Fatal(err)
	}
	first, err := jsonMarshal(codexMessage("user", "损坏之前"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := jsonMarshal(codexMessage("assistant", "损坏之后"))
	if err != nil {
		t.Fatal(err)
	}
	path := writeRaw(t, home, "sessions/2026/10/28/mixed.jsonl", strings.Join([]string{
		meta,
		first,
		"not json at all",
		second,
		`{"type":"mystery-record","payload":{}}`,
	}, "\n")+"\n")

	history, err := readHistoryForTest(sessions.Session{Agent: "codex", File: path}, 0)
	if err != nil {
		t.Fatalf("corrupt records must not fail the page: %v", err)
	}
	if len(history.Messages) != 2 || !historyContains(history, "损坏之前") || !historyContains(history, "损坏之后") {
		t.Fatalf("records around corrupt lines were dropped: %+v", history.Messages)
	}
	warnings := joinedWarnings(history)
	if !strings.Contains(warnings, "损坏") {
		t.Fatalf("corrupt line did not warn: %q", warnings)
	}
	if !strings.Contains(warnings, "暂不支持") || !strings.Contains(warnings, "mystery-record") {
		t.Fatalf("unsupported record did not warn: %q", warnings)
	}
	if len(history.Warnings) != 2 {
		t.Fatalf("expected one aggregated warning per kind, got %v", history.Warnings)
	}
}

// TestHistoryReportsClassifiedWarningDetails proves history uses the same
// taxonomy and machine-readable kinds as scanning, including the distinction
// between corrupt and truncated records.
func TestHistoryReportsClassifiedWarningDetails(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	meta, err := jsonMarshal(codexMeta(codexID, work))
	if err != nil {
		t.Fatal(err)
	}
	first, err := jsonMarshal(codexMessage("user", "仍然可读"))
	if err != nil {
		t.Fatal(err)
	}
	path := writeRaw(t, home, "sessions/2026/10/28/kinds.jsonl", strings.Join([]string{
		meta,
		first,
		"not json at all",
		`{"type":"response_item","payload":`,
		`{"type":"mystery-record","payload":{}}`,
	}, "\n")+"\n")

	history, err := readHistoryForTest(sessions.Session{Agent: "codex", File: path}, 0)
	if err != nil {
		t.Fatalf("classified records must not fail the page: %v", err)
	}
	if !historyContains(history, "仍然可读") {
		t.Fatalf("readable record was dropped: %+v", history.Messages)
	}
	if history.WarningDetails == nil {
		t.Fatal("warningDetails must encode as an array")
	}
	kinds := map[string]string{}
	for _, detail := range history.WarningDetails {
		kinds[detail.Kind] = detail.Message
	}
	for _, want := range []string{"corrupt", "truncated", "unsupported"} {
		if _, ok := kinds[want]; !ok {
			t.Errorf("missing warning kind %q in %+v", want, history.WarningDetails)
		}
	}
	joined := joinedWarnings(history)
	for _, want := range []string{"损坏", "截断", "暂不支持"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}
}

// TestHistoryWarningAggregationIsBounded mirrors the scan guarantee: a page
// with many broken records yields one summary per kind, with counts.
func TestHistoryWarningAggregationIsBounded(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	meta, err := jsonMarshal(codexMeta(codexID, work))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	lines = append(lines, meta)
	for i := 0; i < 30; i++ {
		lines = append(lines, "not json at all")
	}
	for i := 0; i < 30; i++ {
		lines = append(lines, `{"type":"future-`+string(rune('a'+i%26))+`","payload":{}}`)
	}
	path := writeRaw(t, home, "sessions/2026/10/28/noisy.jsonl", strings.Join(lines, "\n")+"\n")

	history, err := readHistoryForTest(sessions.Session{Agent: "codex", File: path}, 0)
	if err != nil {
		t.Fatalf("noisy page must not fail: %v", err)
	}
	if len(history.Warnings) > 3 {
		t.Fatalf("warnings must be aggregated per kind, got %d: %v", len(history.Warnings), history.Warnings)
	}
	joined := joinedWarnings(history)
	if !strings.Contains(joined, "共 30 条") {
		t.Fatalf("aggregated warnings must carry the count:\n%s", joined)
	}
	if !strings.Contains(joined, "等") {
		t.Fatalf("distinct unsupported subjects must be summarised:\n%s", joined)
	}
}

func TestHistoryTreatsTruncatedFinalLineAsInProgress(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	complete, err := jsonMarshal(codexMessage("user", "已完成记录"))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := jsonMarshal(codexMeta(codexID, work))
	if err != nil {
		t.Fatal(err)
	}
	path := writeRaw(t, home, "sessions/2026/10/28/partial.jsonl",
		meta+"\n"+complete+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"尚未写完"`)

	history, err := readHistoryForTest(sessions.Session{Agent: "codex", File: path}, 0)
	if err != nil {
		t.Fatalf("a torn final line is not an error: %v", err)
	}
	if len(history.Warnings) != 0 {
		t.Fatalf("a torn final line must not warn: %v", history.Warnings)
	}
	if !historyContains(history, "已完成记录") {
		t.Fatalf("complete records were dropped: %+v", history.Messages)
	}
	if historyContains(history, "尚未写完") {
		t.Fatalf("torn record was parsed: %+v", history.Messages)
	}
}

func TestHistoryOversizedRecordStillMakesProgress(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	const huge = 3 << 20

	path := writeCodexSession(t, home, "sessions/2026/10/28/huge.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "超大记录之前"),
		codexMessage("user", "超大记录 "+strings.Repeat("x", huge)),
		codexMessage("assistant", "超大记录之后"),
	)
	session := sessions.Session{Agent: "codex", File: path}
	beforeHash := sha256File(t, path)

	var seen []string
	var cursor int64
	pages := 0
	sawOversizeWarning := false
	sawOversizeKind := false
	for {
		history, err := readHistoryForTest(session, cursor)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		seen = append(seen, messageTexts(history)...)
		if strings.Contains(joinedWarnings(history), "2 MiB") {
			sawOversizeWarning = true
		}
		for _, detail := range history.WarningDetails {
			if detail.Kind == "oversized" {
				sawOversizeKind = true
			}
		}
		if !history.HasMore {
			break
		}
		if history.Before >= cursor && cursor != 0 {
			t.Fatalf("page %d: cursor stuck at %d", pages, history.Before)
		}
		if history.Before <= 0 {
			t.Fatalf("page %d: hasMore with cursor %d", pages, history.Before)
		}
		cursor = history.Before
		if pages > 8 {
			t.Fatal("oversized record caused endless pagination")
		}
	}
	if !sawOversizeWarning {
		t.Fatalf("oversized record must warn, warnings: %v", seen)
	}
	if !sawOversizeKind {
		t.Fatalf("oversized warning must carry its machine-readable kind, warnings: %v", seen)
	}
	joined := strings.Join(seen, "\n")
	if !strings.Contains(joined, "超大记录之前") || !strings.Contains(joined, "超大记录之后") {
		t.Fatalf("readable records around the oversized line were lost: %v", seen)
	}
	if strings.Contains(joined, strings.Repeat("x", 100)) {
		t.Fatal("oversized record content must not be rendered")
	}
	if after := sha256File(t, path); after != beforeHash {
		t.Fatal("reading history changed native transcript bytes")
	}
}

func TestHistoryOversizedInProgressTailKeepsEarlierRecordsReachable(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	path := writeCodexSession(t, home, "sessions/2026/10/28/partial-huge.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "更早的消息"),
	)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("y", 3<<20)); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	session := sessions.Session{Agent: "codex", File: path}
	var cursor int64
	for pages := 0; pages < 8; pages++ {
		history, err := readHistoryForTest(session, cursor)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if historyContains(history, "更早的消息") {
			return
		}
		if !history.HasMore {
			t.Fatalf("earlier record became unreachable; last page %+v", history)
		}
		if history.Before >= cursor && cursor != 0 {
			t.Fatalf("cursor stuck at %d", history.Before)
		}
		cursor = history.Before
	}
	t.Fatal("pagination never reached the earlier record")
}

func TestHistoryRejectsStaleCursor(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	path := writeCodexSession(t, home, "sessions/2026/10/28/shrink.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", strings.Repeat("x", 3<<20)),
		codexMessage("assistant", "最新"),
	)
	session := sessions.Session{Agent: "codex", File: path}
	history, err := readHistoryForTest(session, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !history.HasMore || history.Before <= 0 {
		t.Fatalf("expected a first page with an older page pending: %+v", history)
	}

	// The native file shrinks (for example a rewritten session); the cursor is
	// now beyond the end and must be rejected instead of returning garbage.
	small := writeCodexSession(t, home, "sessions/2026/10/28/shrink.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("assistant", "很短"),
	)
	_, err = readHistoryForTest(sessions.Session{Agent: "codex", File: small}, history.Before)
	if !errors.Is(err, sessions.ErrStaleCursor) {
		t.Fatalf("want sessions.ErrStaleCursor, got %v", err)
	}
}

func TestHistoryEmptyFileEncodesArrays(t *testing.T) {
	home := t.TempDir()
	path := writeRaw(t, home, "sessions/2026/10/28/empty.jsonl", "")

	history, err := readHistoryForTest(sessions.Session{Agent: "codex", File: path}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if history.Messages == nil || history.Warnings == nil {
		t.Fatalf("empty history must encode arrays, got %+v", history)
	}
	if len(history.Messages) != 0 || history.HasMore || history.Before != 0 {
		t.Fatalf("empty file returned %+v", history)
	}
}
