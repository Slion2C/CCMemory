package claude

import (
	"encoding/json"
	"testing"

	sessions "agentrepo/internal/sessions"
)

// turnLine marshals one native Claude JSONL record and terminates it the way
// the Agent does.
func turnLine(t *testing.T, record map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return append(data, '\n')
}

func userTurn(content any) map[string]any {
	return map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": content},
	}
}

func assistantTurn(stopReason string, content []any) map[string]any {
	message := map[string]any{"role": "assistant", "content": content}
	if stopReason != "" {
		message["stop_reason"] = stopReason
	}
	return map[string]any{"type": "assistant", "message": message}
}

func toolUseBlock(name string) map[string]any {
	return map[string]any{"type": "tool_use", "id": "t1", "name": name, "input": map[string]any{"command": "ls"}}
}

func textBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func toolResultBlock(callID string) map[string]any {
	return map[string]any{"type": "tool_result", "tool_use_id": callID, "content": "ok"}
}

// A plain-string user prompt is a genuine user turn. Before the RawMessage
// fix the whole record failed to decode, so the scan fell through to an older
// record and reported that turn's state instead.
func TestDeriveTurnStatePlainStringUserContent(t *testing.T) {
	tail := turnLine(t, assistantTurn("tool_use", []any{toolUseBlock("Bash")}))
	tail = append(tail, turnLine(t, userTurn("继续修复"))...)
	if got := DeriveTurnState(tail); got != sessions.TurnIdle {
		t.Fatalf("plain-string user prompt = %q, want idle", got)
	}

	// The same record without the older tool_use must also stay idle rather
	// than defaulting via an empty scan.
	if got := DeriveTurnState(turnLine(t, userTurn("只有一条用户消息"))); got != sessions.TurnIdle {
		t.Fatalf("single user prompt = %q, want idle", got)
	}
}

// Sidechain records describe a sub-agent conversation and must never decide
// the state of the main turn.
func TestDeriveTurnStateSkipsSidechainTurns(t *testing.T) {
	// A finished main turn followed by a sidechain tool call: the sidechain
	// must not make the session look like it is running a tool.
	sidechainTool := assistantTurn("tool_use", []any{toolUseBlock("Read")})
	sidechainTool["isSidechain"] = true
	tail := turnLine(t, assistantTurn("end_turn", []any{textBlock("完成")}))
	tail = append(tail, turnLine(t, sidechainTool)...)
	if got := DeriveTurnState(tail); got != sessions.TurnIdle {
		t.Fatalf("sidechain tool_use = %q, want idle", got)
	}

	// A main tool call followed by a sidechain tool result: the newest main
	// turn is still waiting for the tool, not for a result the sidechain saw.
	sidechainResult := userTurn([]any{toolResultBlock("t1")})
	sidechainResult["isSidechain"] = true
	tail = turnLine(t, assistantTurn("tool_use", []any{toolUseBlock("Bash")}))
	tail = append(tail, turnLine(t, sidechainResult)...)
	if got := DeriveTurnState(tail); got != sessions.TurnRunningTool {
		t.Fatalf("sidechain tool_result = %q, want running_tool", got)
	}

	// A transcript made only of sidechain records proves nothing about the
	// main conversation.
	onlySidechain := turnLine(t, sidechainTool)
	if got := DeriveTurnState(onlySidechain); got != sessions.TurnIdle {
		t.Fatalf("sidechain-only tail = %q, want idle", got)
	}
}

// An array-shaped user record whose block is a tool result means the Agent is
// still reading the result; the raw-message parsing must keep recognising it.
func TestDeriveTurnStateArrayToolResult(t *testing.T) {
	tail := turnLine(t, userTurn([]any{toolResultBlock("t1")}))
	if got := DeriveTurnState(tail); got != sessions.TurnThinking {
		t.Fatalf("array tool_result = %q, want thinking", got)
	}

	// An array of plain text blocks is the human's prompt and stays idle.
	tail = turnLine(t, userTurn([]any{textBlock("继续")}))
	if got := DeriveTurnState(tail); got != sessions.TurnIdle {
		t.Fatalf("array text prompt = %q, want idle", got)
	}
}

// Cumulative mixed records must be classified by the newest decisive record.
func TestDeriveTurnStateMixedRecords(t *testing.T) {
	steps := []struct {
		line []byte
		want sessions.TurnState
	}{
		{turnLine(t, assistantTurn("tool_use", []any{toolUseBlock("Bash")})), sessions.TurnRunningTool},
		{turnLine(t, userTurn([]any{toolResultBlock("t1")})), sessions.TurnThinking},
		{turnLine(t, assistantTurn("end_turn", []any{textBlock("好了")})), sessions.TurnIdle},
		{turnLine(t, userTurn("继续")), sessions.TurnIdle},
		{turnLine(t, assistantTurn("", []any{textBlock("流式中")})), sessions.TurnIdle},
		{turnLine(t, assistantTurn("max_tokens", []any{textBlock("被截断")})), sessions.TurnThinking},
		{turnLine(t, assistantTurn("tool_use", []any{toolUseBlock("Edit")})), sessions.TurnRunningTool},
	}
	var tail []byte
	for i, step := range steps {
		tail = append(tail, step.line...)
		if got := DeriveTurnState(tail); got != step.want {
			t.Fatalf("step %d = %q, want %q", i, got, step.want)
		}
	}

	// Non-record lines and empty lines in between must not blur the decision.
	tail = append(tail, []byte("\nnot-json\n")...)
	if got := DeriveTurnState(tail); got != sessions.TurnRunningTool {
		t.Fatalf("after junk lines = %q, want running_tool", got)
	}
}
