package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testSummaryPrompt = "请立即输出交接摘要。严格遵循摘要技能，只输出六段正文。"

func seedFakeThread(t *testing.T, stateDir, threadID, cwd string) {
	t.Helper()
	state := map[string]any{
		"threads": map[string]any{
			threadID: map[string]any{
				"id":        threadID,
				"cwd":       cwd,
				"path":      filepath.Join(stateDir, "sessions", threadID+".jsonl"),
				"ephemeral": false,
				"turns": []any{map[string]any{
					"id":     "fake-turn-0",
					"status": "completed",
					"items": []any{
						map[string]any{
							"type": "userMessage",
							"id":   "fake-turn-0-user",
							"content": []any{
								map[string]any{"type": "text", "text": "源会话用户消息"},
							},
						},
						map[string]any{
							"type": "agentMessage",
							"id":   "fake-turn-0-assistant",
							"content": []any{
								map[string]any{"type": "output_text", "text": "上一轮的回答"},
							},
						},
					},
				}},
			},
		},
		"nextId": 10,
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResumeTurnStartsReadOnlyTurnAndReturnsAssistantText(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	threadID := "thread-summary-1"
	seedFakeThread(t, stateDir, threadID, workDir)
	client := newTestClient(t, stateDir, "0.166.0", "assistant-reply")
	t.Setenv("AGENTREPO_FAKE_ASSISTANT_TEXT", "## 主要请求和意图\n完成交接摘要")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := client.ResumeTurn(ctx, ResumeTurnRequest{ThreadID: threadID, CWD: workDir, Message: testSummaryPrompt})
	if err != nil {
		t.Fatalf("ResumeTurn 失败：%v", err)
	}
	if result.TurnID == "" || result.TurnStatus != "completed" {
		t.Fatalf("轮次结果 = %+v", result)
	}
	if !strings.Contains(result.Text, "## 主要请求和意图") {
		t.Fatalf("助手文本 = %q", result.Text)
	}

	state := readFakeState(t, stateDir)
	assertContains(t, requestMethods(state), "thread/resume")
	assertContains(t, requestMethods(state), "turn/start")
	assertContains(t, requestMethods(state), "thread/turns/list")
	assertRequestParams(t, state, "thread/resume", func(params map[string]any) {
		if params["threadId"] != threadID || params["cwd"] != workDir {
			t.Fatalf("thread/resume 参数 = %v", params)
		}
		if params["approvalPolicy"] != "never" || params["sandbox"] != "read-only" {
			t.Fatalf("thread/resume 未使用只读沙箱/禁止审批：%v", params)
		}
	})
	assertRequestParams(t, state, "turn/start", func(params map[string]any) {
		if params["threadId"] != threadID || params["approvalPolicy"] != "never" {
			t.Fatalf("turn/start 参数 = %v", params)
		}
		policy, _ := params["sandboxPolicy"].(map[string]any)
		if policy["type"] != "readOnly" {
			t.Fatalf("turn/start sandboxPolicy = %v", params["sandboxPolicy"])
		}
		input, _ := params["input"].([]any)
		if len(input) != 1 {
			t.Fatalf("turn/start input = %v", params["input"])
		}
		message, _ := input[0].(map[string]any)
		if message["text"] != testSummaryPrompt {
			t.Fatalf("turn/start 指令 = %v", message["text"])
		}
	})
}

func TestResumeTurnReturnsPersistedTextAfterTimeout(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	threadID := "thread-summary-2"
	seedFakeThread(t, stateDir, threadID, workDir)
	client := newTestClient(t, stateDir, "0.166.0", "assistant-no-completion")
	t.Setenv("AGENTREPO_FAKE_ASSISTANT_TEXT", "## 主要请求和意图\n超时但已写入")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := client.ResumeTurn(ctx, ResumeTurnRequest{
		ThreadID: threadID, CWD: workDir, Message: testSummaryPrompt, TurnTimeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("已拿到助手文本时不应因超时失败：%v", err)
	}
	if result.TurnStatus != "timeout" {
		t.Fatalf("轮次状态 = %q", result.TurnStatus)
	}
	if !strings.Contains(result.Text, "超时但已写入") {
		t.Fatalf("助手文本 = %q", result.Text)
	}
}

func TestResumeTurnFailsOnTimeoutWithoutText(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	threadID := "thread-summary-3"
	seedFakeThread(t, stateDir, threadID, workDir)
	client := newTestClient(t, stateDir, "0.166.0", "no-completion")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := client.ResumeTurn(ctx, ResumeTurnRequest{
		ThreadID: threadID, CWD: workDir, Message: testSummaryPrompt, TurnTimeout: 300 * time.Millisecond,
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("错误 = %v，期望 ErrTimeout", err)
	}
}

func TestResumeTurnReturnsEmptyTextForCompletedTurnWithoutAssistant(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	threadID := "thread-summary-4"
	seedFakeThread(t, stateDir, threadID, workDir)
	client := newTestClient(t, stateDir, "0.166.0", "")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := client.ResumeTurn(ctx, ResumeTurnRequest{ThreadID: threadID, CWD: workDir, Message: testSummaryPrompt})
	if err != nil {
		t.Fatalf("ResumeTurn 失败：%v", err)
	}
	if result.TurnStatus != "completed" || strings.TrimSpace(result.Text) != "" {
		t.Fatalf("结果 = %+v", result)
	}
}

func TestResumeTurnRejectsUnknownThreadAndEmptyMessage(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := client.ResumeTurn(ctx, ResumeTurnRequest{ThreadID: "missing", CWD: workDir, Message: testSummaryPrompt}); err == nil {
		t.Fatal("未知线程必须失败")
	}
	if _, err := client.ResumeTurn(ctx, ResumeTurnRequest{ThreadID: "thread", CWD: workDir, Message: "  "}); !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("空指令错误 = %v，期望 ErrInvalidResult", err)
	}
}
