package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

const testInjection = "## 主要请求和意图\n继续实现跨 Agent 交接。\n\n---\n交接来源\n源会话：测试（lineage-1）\n---\n这是从另一个 Agent 会话交接来的摘要。请仅回复“已收到”，不要执行任何任务、不要修改任何文件，等待用户后续指令。"

func TestCreateInjectsFirstMessageAndVerifiesRecovery(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := client.Create(ctx, CreateRequest{CWD: workDir, Message: testInjection})
	if err != nil {
		t.Fatalf("Create 失败：%v", err)
	}
	if result.ThreadID == "" || result.NativePath == "" {
		t.Fatalf("结果缺少线程标识：%+v", result)
	}
	if !result.Recovered {
		t.Fatal("未标记为可恢复")
	}
	if !result.FirstTurnCompleted || result.TurnStatus != "completed" {
		t.Fatalf("首轮状态 = %+v", result)
	}

	state := readFakeState(t, stateDir)
	thread := state.Threads[result.ThreadID]
	if thread == nil {
		t.Fatalf("fake state 中没有线程 %s", result.ThreadID)
	}
	if len(thread.Turns) != 1 {
		t.Fatalf("轮次数 = %d", len(thread.Turns))
	}
	first := thread.Turns[0]
	if len(first.Items) != 1 || first.Items[0].Type != "userMessage" {
		t.Fatalf("首轮条目 = %+v", first.Items)
	}
	if first.Items[0].Content[0].Text != testInjection {
		t.Fatalf("注入消息被改写：%q", first.Items[0].Content[0].Text)
	}
	if first.Status != "completed" {
		t.Fatalf("首轮状态 = %q", first.Status)
	}

	assertRequestParams(t, state, "thread/start", func(params map[string]any) {
		if params["cwd"] != workDir {
			t.Fatalf("thread/start cwd = %v，期望 %s", params["cwd"], workDir)
		}
		if params["approvalPolicy"] != "never" || params["sandbox"] != "read-only" {
			t.Fatalf("thread/start 未使用只读沙箱/禁止审批：%v", params)
		}
	})
	assertRequestParams(t, state, "turn/start", func(params map[string]any) {
		if params["threadId"] != result.ThreadID {
			t.Fatalf("turn/start threadId = %v", params["threadId"])
		}
		if params["approvalPolicy"] != "never" {
			t.Fatalf("turn/start approvalPolicy = %v", params["approvalPolicy"])
		}
		policy, _ := params["sandboxPolicy"].(map[string]any)
		if policy["type"] != "readOnly" {
			t.Fatalf("turn/start sandboxPolicy = %v", params["sandboxPolicy"])
		}
		input, _ := params["input"].([]any)
		if len(input) != 1 {
			t.Fatalf("turn/start input = %v", params["input"])
		}
		text, _ := input[0].(map[string]any)
		if text["type"] != "text" || text["text"] != testInjection {
			t.Fatalf("turn/start 注入消息不正确：%v", input[0])
		}
	})
	assertRequestParams(t, state, "thread/resume", func(params map[string]any) {
		if params["threadId"] != result.ThreadID {
			t.Fatalf("thread/resume threadId = %v", params["threadId"])
		}
		if params["cwd"] != workDir {
			t.Fatalf("thread/resume cwd = %v", params["cwd"])
		}
		if params["approvalPolicy"] != "never" || params["sandbox"] != "read-only" {
			t.Fatalf("thread/resume 未使用只读沙箱/禁止审批：%v", params)
		}
	})
	assertRequestParams(t, state, "thread/turns/list", func(params map[string]any) {
		if params["threadId"] != result.ThreadID {
			t.Fatalf("thread/turns/list threadId = %v", params["threadId"])
		}
		if params["itemsView"] != "full" {
			t.Fatalf("thread/turns/list itemsView = %v", params["itemsView"])
		}
	})
}

func TestCreateTreatsFirstTurnTimeoutAsRecoverable(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "no-completion")
	client.cfg.TurnTimeout = 300 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	result, err := client.Create(ctx, CreateRequest{CWD: workDir, Message: testInjection})
	if err != nil {
		t.Fatalf("首轮超时但消息已持久化时应判定可恢复：%v", err)
	}
	if time.Since(started) < client.cfg.TurnTimeout {
		t.Fatal("未等待首轮超时")
	}
	if result.FirstTurnCompleted {
		t.Fatal("首轮不应标记为完成")
	}
	if result.TurnStatus != "timeout" {
		t.Fatalf("首轮状态 = %q", result.TurnStatus)
	}
	if !result.Recovered {
		t.Fatal("resume 能看到注入消息时应判定可恢复")
	}
	state := readFakeState(t, stateDir)
	thread := state.Threads[result.ThreadID]
	if thread == nil || len(thread.Turns) != 1 || len(thread.Turns[0].Items) != 1 {
		t.Fatalf("fake state 中缺少注入消息：%+v", thread)
	}
	if thread.Turns[0].Items[0].Content[0].Text != testInjection {
		t.Fatal("注入消息内容不一致")
	}
}

func TestCreateFailsWhenInjectionMessageMissing(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "drop-message")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := client.Create(ctx, CreateRequest{CWD: workDir, Message: testInjection})
	if err == nil {
		t.Fatal("历史中缺少注入消息时必须失败")
	}
	if !errors.Is(err, ErrInjectionMissing) {
		t.Fatalf("错误 = %v，期望 ErrInjectionMissing", err)
	}
	var createErr *CreateError
	if !errors.As(err, &createErr) {
		t.Fatalf("错误类型 = %T", err)
	}
	if createErr.Phase != "verify" || createErr.ThreadID == "" || createErr.ThreadID != result.ThreadID {
		t.Fatalf("CreateError = %+v", createErr)
	}
}

func TestCreateReportsRPCErrorWithThreadID(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "rpc-turn-error")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := client.Create(ctx, CreateRequest{CWD: t.TempDir(), Message: testInjection})
	if err == nil {
		t.Fatal("turn/start 返回错误时必须失败")
	}
	if !errors.Is(err, ErrRPC) {
		t.Fatalf("错误 = %v，期望 ErrRPC", err)
	}
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		t.Fatalf("错误类型 = %T", err)
	}
	if rpc.Method != "turn/start" || rpc.Code != -32600 {
		t.Fatalf("RPCError = %+v", rpc)
	}
	var createErr *CreateError
	if !errors.As(err, &createErr) {
		t.Fatalf("错误类型 = %T", err)
	}
	if createErr.Phase != "turn/start" || createErr.ThreadID == "" || createErr.ThreadID != result.ThreadID {
		t.Fatalf("CreateError = %+v", createErr)
	}
}

func TestCreateReportsProcessExit(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "exit-mid-turn")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := client.Create(ctx, CreateRequest{CWD: t.TempDir(), Message: testInjection})
	if err == nil {
		t.Fatal("app-server 中途退出时必须失败")
	}
	if !errors.Is(err, ErrProcessExited) {
		t.Fatalf("错误 = %v，期望 ErrProcessExited", err)
	}
	var createErr *CreateError
	if !errors.As(err, &createErr) {
		t.Fatalf("错误类型 = %T", err)
	}
	if createErr.Phase != "turn_wait" || createErr.ThreadID == "" || createErr.ThreadID != result.ThreadID {
		t.Fatalf("CreateError = %+v", createErr)
	}
}

func TestCreateRejectsUnsafeThreadConfiguration(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "unsafe-thread")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := client.Create(ctx, CreateRequest{CWD: t.TempDir(), Message: testInjection})
	if err == nil {
		t.Fatal("app-server 未应用只读沙箱时必须失败")
	}
	if !errors.Is(err, ErrUnsafeConfig) {
		t.Fatalf("错误 = %v，期望 ErrUnsafeConfig", err)
	}
	var createErr *CreateError
	if !errors.As(err, &createErr) || createErr.Phase != "thread/start" || createErr.ThreadID == "" || createErr.ThreadID != result.ThreadID {
		t.Fatalf("CreateError = %+v", createErr)
	}
}

func TestCreateRejectsWrongCWD(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "wrong-cwd")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := client.Create(ctx, CreateRequest{CWD: t.TempDir(), Message: testInjection})
	if err == nil {
		t.Fatal("app-server 返回不同工作目录时必须失败")
	}
	if !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("错误 = %v，期望 ErrInvalidResult", err)
	}
	var createErr *CreateError
	if !errors.As(err, &createErr) || createErr.Phase != "thread/start" || createErr.ThreadID == "" {
		t.Fatalf("CreateError = %+v", createErr)
	}
}

func TestCreateAcceptsFailedFirstTurnWhenMessageIsRecoverable(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "turn-failed")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := client.Create(ctx, CreateRequest{CWD: t.TempDir(), Message: testInjection})
	if err != nil {
		t.Fatalf("注入消息可恢复时不应因首轮失败而失败：%v", err)
	}
	if result.FirstTurnCompleted || result.TurnStatus != "failed" || result.TurnError != "simulated turn failure" {
		t.Fatalf("首轮结果 = %+v", result)
	}
	if !result.Recovered {
		t.Fatal("未标记为可恢复")
	}
}

func TestCreateReportsOutputLimit(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "flood-output")
	client.cfg.OutputLimit = 16 << 10

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := client.Create(ctx, CreateRequest{CWD: t.TempDir(), Message: testInjection})
	if err == nil {
		t.Fatal("输出超过上限时必须失败")
	}
	if !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("错误 = %v，期望 ErrOutputLimit", err)
	}
}

func assertRequestParams(t *testing.T, state *fakeState, method string, assert func(map[string]any)) {
	t.Helper()
	found := false
	for _, req := range state.Requests {
		if req.Method != method {
			continue
		}
		found = true
		var params map[string]any
		if err := json.Unmarshal(req.Params, &params); err != nil {
			t.Fatalf("%s 参数不是 JSON 对象：%v", method, err)
		}
		assert(params)
	}
	if !found {
		t.Fatalf("没有记录到 %s 请求：%v", method, requestMethods(state))
	}
}
