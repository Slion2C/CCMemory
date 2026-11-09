package agents

import (
	"encoding/json"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

// metaAt returns the structured metadata at index i, failing the test when the
// block has none. A structured block without metadata is the exact regression
// the GUI would show as an empty card.
func metaAt(t *testing.T, messages []sessions.Message, i int) *sessions.StructuredMeta {
	t.Helper()
	if i >= len(messages) {
		t.Fatalf("only %d messages decoded", len(messages))
	}
	if messages[i].Meta == nil {
		t.Fatalf("message %d has no structured metadata: %+v", i, messages[i])
	}
	return messages[i].Meta
}

func TestClaudeToolCallCarriesCorrelationAndSummary(t *testing.T) {
	adapter := mustAdapter(t, "claude")
	messages, warnings := adapter.Decode(record(t, map[string]any{
		"type": "assistant",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{
				"type":  "tool_use",
				"id":    "toolu_01",
				"name":  "Bash",
				"input": map[string]string{"command": "go test ./internal/agents/...", "description": "run tests"},
			},
		}},
	}))
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	meta := metaAt(t, messages, 0)
	if meta.Kind != sessions.BlockToolCall || meta.CallID != "toolu_01" || meta.ToolName != "Bash" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if meta.Summary != "go test ./internal/agents/..." {
		t.Fatalf("summary = %q", meta.Summary)
	}
}

func TestClaudeEditProducesBoundedDiffSummary(t *testing.T) {
	adapter := mustAdapter(t, "claude")
	messages, _ := adapter.Decode(record(t, map[string]any{
		"type": "assistant",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{
				"type": "tool_use",
				"id":   "toolu_edit",
				"name": "Edit",
				"input": map[string]string{
					"file_path":  "internal/app/mode.go",
					"old_string": "old one\nold two",
					"new_string": "new one",
				},
			},
		}},
	}))
	meta := metaAt(t, messages, 0)
	if len(meta.Files) != 1 {
		t.Fatalf("files = %+v", meta.Files)
	}
	file := meta.Files[0]
	if file.Path != "internal/app/mode.go" || file.Additions != 1 || file.Deletions != 2 {
		t.Fatalf("unexpected summary: %+v", file)
	}
	if !strings.Contains(file.Preview, "-old one") || !strings.Contains(file.Preview, "+new one") {
		t.Fatalf("preview does not show both sides: %q", file.Preview)
	}
	if len(strings.Split(file.Preview, "\n")) > 24 {
		t.Fatalf("preview is not bounded: %q", file.Preview)
	}
}

func TestClaudeWritePreviewStaysBoundedForHugeFiles(t *testing.T) {
	adapter := mustAdapter(t, "claude")
	var content strings.Builder
	for i := 0; i < 5000; i++ {
		content.WriteString("line ")
		content.WriteString(strings.Repeat("x", 40))
		content.WriteString("\n")
	}
	messages, _ := adapter.Decode(record(t, map[string]any{
		"type": "assistant",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{
				"type":  "tool_use",
				"id":    "toolu_write",
				"name":  "Write",
				"input": map[string]string{"file_path": "big.txt", "content": content.String()},
			},
		}},
	}))
	meta := metaAt(t, messages, 0)
	if len(meta.Files) != 1 {
		t.Fatalf("files = %+v", meta.Files)
	}
	lines := strings.Split(meta.Files[0].Preview, "\n")
	if len(lines) > 24 {
		t.Fatalf("preview has %d lines", len(lines))
	}
	if len(meta.Files[0].Preview) > 24*200 {
		t.Fatalf("preview has %d bytes", len(meta.Files[0].Preview))
	}
}

func TestClaudeTodoAndQuestionBecomeTheirOwnBlocks(t *testing.T) {
	adapter := mustAdapter(t, "claude")
	messages, _ := adapter.Decode(record(t, map[string]any{
		"type": "assistant",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{
				"type": "tool_use",
				"id":   "toolu_todo",
				"name": "TodoWrite",
				"input": map[string]any{"todos": []any{
					map[string]any{"content": "写归一化层", "status": "completed"},
					map[string]any{"content": "加 SSE 流", "status": "in_progress"},
					map[string]any{"content": "做前端", "status": "pending"},
				}},
			},
			map[string]any{
				"type": "tool_use",
				"id":   "toolu_ask",
				"name": "AskUserQuestion",
				"input": map[string]any{"questions": []any{
					map[string]any{
						"question": "是否保留旧的历史接口？",
						"header":   "兼容性",
						"options": []any{
							map[string]any{"label": "保留", "description": "旧客户端继续可用"},
							map[string]any{"label": "移除"},
						},
					},
				}},
			},
		}},
	}))
	plan := metaAt(t, messages, 0)
	if plan.Kind != sessions.BlockPlan || len(plan.Plan) != 3 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if plan.Plan[1].Status != "in_progress" || plan.Plan[2].Step != "做前端" {
		t.Fatalf("unexpected plan steps: %+v", plan.Plan)
	}
	question := metaAt(t, messages, 1)
	if question.Kind != sessions.BlockQuestion || len(question.Questions) != 1 {
		t.Fatalf("unexpected question: %+v", question)
	}
	if got := question.Questions[0].Options; len(got) != 2 || got[0] != "保留" {
		t.Fatalf("options = %+v", got)
	}
}

func TestClaudeToolResultUsesRecordPatch(t *testing.T) {
	adapter := mustAdapter(t, "claude")
	messages, _ := adapter.Decode(record(t, map[string]any{
		"type": "user",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{
				"type":        "tool_result",
				"tool_use_id": "toolu_edit",
				"content":     "The file has been updated.",
			},
		}},
		"toolUseResult": map[string]any{
			"filePath": "internal/app/mode.go",
			"structuredPatch": []any{
				map[string]any{"lines": []string{"-old", "+new one", "+new two"}},
			},
		},
	}))
	meta := metaAt(t, messages, 0)
	if meta.Kind != sessions.BlockToolResult || meta.CallID != "toolu_edit" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if len(meta.Files) != 1 || meta.Files[0].Additions != 2 || meta.Files[0].Deletions != 1 {
		t.Fatalf("unexpected files: %+v", meta.Files)
	}
}

func TestCodexToolCallsPairByCallID(t *testing.T) {
	adapter := mustAdapter(t, "codex")
	call, _ := adapter.Decode(record(t, map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type":      "function_call",
			"name":      "shell",
			"call_id":   "call_abc",
			"arguments": `{"command":["go","test","./..."]}`,
		},
	}))
	callMeta := metaAt(t, call, 0)
	if callMeta.CallID != "call_abc" || callMeta.Summary != "go test ./..." {
		t.Fatalf("unexpected call meta: %+v", callMeta)
	}
	result, _ := adapter.Decode(record(t, map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type":    "function_call_output",
			"call_id": "call_abc",
			"output":  "ok",
		},
	}))
	resultMeta := metaAt(t, result, 0)
	if resultMeta.CallID != "call_abc" || resultMeta.Kind != sessions.BlockToolResult {
		t.Fatalf("unexpected result meta: %+v", resultMeta)
	}
}

func TestCodexApplyPatchProducesFileSummaries(t *testing.T) {
	adapter := mustAdapter(t, "codex")
	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: internal/app/mode.go",
		"@@",
		"-old line",
		"+new line",
		"+another line",
		"*** Add File: docs/new.md",
		"+# 新文档",
		"*** End Patch",
	}, "\n")
	messages, _ := adapter.Decode(record(t, map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type":    "custom_tool_call",
			"name":    "apply_patch",
			"call_id": "call_patch",
			"input":   patch,
		},
	}))
	meta := metaAt(t, messages, 0)
	if len(meta.Files) != 2 {
		t.Fatalf("files = %+v", meta.Files)
	}
	if meta.Files[0].Path != "internal/app/mode.go" || meta.Files[0].Additions != 2 || meta.Files[0].Deletions != 1 {
		t.Fatalf("unexpected first file: %+v", meta.Files[0])
	}
	if meta.Files[1].Path != "docs/new.md" || meta.Files[1].Additions != 1 {
		t.Fatalf("unexpected second file: %+v", meta.Files[1])
	}
}

func TestCodexPlanAndApproval(t *testing.T) {
	adapter := mustAdapter(t, "codex")
	plan, _ := adapter.Decode(record(t, map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type":      "function_call",
			"name":      "update_plan",
			"call_id":   "call_plan",
			"arguments": `{"plan":[{"step":"收集日志","status":"completed"},{"step":"定位原因","status":"in_progress"}]}`,
		},
	}))
	meta := metaAt(t, plan, 0)
	if meta.Kind != sessions.BlockPlan || len(meta.Plan) != 2 {
		t.Fatalf("unexpected plan: %+v", meta)
	}

	approval, warnings := adapter.Decode(record(t, map[string]any{
		"type": "event_msg",
		"payload": map[string]any{
			"type":    "exec_approval_request",
			"command": "rm -rf build",
		},
	}))
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	approvalMeta := metaAt(t, approval, 0)
	if approvalMeta.Kind != sessions.BlockApprovalRequest || !strings.Contains(approvalMeta.Summary, "rm -rf build") {
		t.Fatalf("unexpected approval: %+v", approvalMeta)
	}
}

func TestUnknownCodexEventStaysSilent(t *testing.T) {
	adapter := mustAdapter(t, "codex")
	messages, warnings := adapter.Decode(record(t, map[string]any{
		"type":    "event_msg",
		"payload": map[string]any{"type": "background_bookkeeping"},
	}))
	if len(messages) != 0 || len(warnings) != 0 {
		t.Fatalf("messages=%+v warnings=%v", messages, warnings)
	}
}

func TestDeriveTurnState(t *testing.T) {
	thinking := []byte(`{"type":"response_item","payload":{"type":"message","role":"user"}}` + "\n")
	if got := codexState(t, thinking); got != sessions.TurnIdle {
		t.Fatalf("codex user tail = %q", got)
	}
	running := []byte(`{"type":"response_item","payload":{"type":"message","role":"user"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c1"}}` + "\n")
	if got := codexState(t, running); got != sessions.TurnRunningTool {
		t.Fatalf("codex running tail = %q", got)
	}
	approval := []byte(`{"type":"event_msg","payload":{"type":"apply_patch_approval_request"}}` + "\n")
	if got := codexState(t, approval); got != sessions.TurnAwaitingApproval {
		t.Fatalf("codex approval tail = %q", got)
	}

	done := []byte(`{"type":"assistant","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"好了"}]}}` + "\n")
	if got := claudeState(t, done); got != sessions.TurnIdle {
		t.Fatalf("claude idle tail = %q", got)
	}
	tool := []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash"}]}}` + "\n")
	if got := claudeState(t, tool); got != sessions.TurnRunningTool {
		t.Fatalf("claude running tail = %q", got)
	}
}

func TestStructuredMetaIsRedactedBeforeUpload(t *testing.T) {
	messages := []sessions.Message{{
		Role: "tool",
		Text: "Bash\ncurl -H 'Authorization: Bearer abcdef'",
		Meta: &sessions.StructuredMeta{
			Kind:    sessions.BlockToolCall,
			Summary: "export API_KEY=sk-ant-abcdefghijklmnopqrstuvwxyz012345",
			Files:   []sessions.DiffFileSummary{{Path: "a.go", Preview: "token=sk-ant-abcdefghijklmnopqrstuvwxyz012345"}},
		},
	}}
	redacted := redact.Messages(messages)
	if strings.Contains(redacted[0].Meta.Summary, "sk-ant-") || strings.Contains(redacted[0].Meta.Files[0].Preview, "sk-ant-") {
		t.Fatalf("structured metadata leaked a secret: %+v", redacted[0].Meta)
	}
	if messages[0].Meta.Summary == redacted[0].Meta.Summary {
		t.Fatalf("redaction must copy, not mutate the original")
	}
}

func codexState(t *testing.T, tail []byte) sessions.TurnState {
	t.Helper()
	return codex.DeriveTurnState(tail)
}

func claudeState(t *testing.T, tail []byte) sessions.TurnState {
	t.Helper()
	return claude.DeriveTurnState(tail)
}

func TestStructuredMetaJSONIsOmittedWhenEmpty(t *testing.T) {
	data, err := json.Marshal(sessions.Message{Role: "user", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "meta") {
		t.Fatalf("plain message grew: %s", data)
	}
}
