package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CreateRequest describes one irreversible target-session creation. The
// injected message becomes the first visible user message of a new thread.
type CreateRequest struct {
	CWD         string
	Message     string
	TurnTimeout time.Duration
}

// CreateResult reports the native thread identity and how the first turn
// ended. Recovered is true only after a fresh app-server process resumed the
// thread and found the injected message in its persisted history.
type CreateResult struct {
	ThreadID           string
	NativePath         string
	TurnID             string
	Version            string
	FirstTurnCompleted bool
	TurnStatus         string
	TurnError          string
	Recovered          bool
}

// Create starts a thread in a read-only, never-approve configuration, injects
// the handoff message as the first user turn, then restarts the app-server and
// verifies with thread/resume plus full paginated history that the message is
// durable. A first-turn timeout is recoverable when the message is visible on
// resume; a missing message is a creation failure.
func (c *Client) Create(ctx context.Context, req CreateRequest) (CreateResult, error) {
	absCWD, err := probeCWD(req.CWD)
	if err != nil {
		return CreateResult{}, &CreateError{Phase: "validate", Err: err}
	}
	if strings.TrimSpace(req.Message) == "" {
		return CreateResult{}, &CreateError{Phase: "validate", Err: &ProtocolError{Reason: "注入消息为空"}}
	}
	turnTimeout := req.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = c.cfg.TurnTimeout
	}

	first, err := c.startProcess(ctx)
	if err != nil {
		return CreateResult{}, &CreateError{Phase: "start", Err: err}
	}
	if _, err := first.initialize(ctx, c.cfg.ClientVersion); err != nil {
		_ = first.Close()
		return CreateResult{}, &CreateError{Phase: "initialize", Err: unsupportedFromRPC(err)}
	}

	start, err := first.threadStart(ctx, threadStartParams{
		CWD:            absCWD,
		ApprovalPolicy: "never",
		Sandbox:        "read-only",
	})
	if err != nil {
		_ = first.Close()
		return CreateResult{}, &CreateError{Phase: "thread/start", Err: unsupportedFromRPC(err)}
	}
	threadID := start.Thread.ID
	if threadID == "" {
		_ = first.Close()
		return CreateResult{}, &CreateError{Phase: "thread/start", Err: &ProtocolError{Reason: "thread/start 未返回线程 ID"}}
	}
	result := CreateResult{
		ThreadID:   threadID,
		NativePath: normalizeNativePath(start.Thread.Path),
		Version:    start.Thread.CLIVersion,
	}
	if !samePath(threadCWD(start), absCWD) {
		_ = first.Close()
		return result, &CreateError{Phase: "thread/start", ThreadID: threadID, Err: &ProtocolError{
			Reason: "thread/start 返回了不同的工作目录",
			Detail: fmt.Sprintf("请求 %s，返回 %s", absCWD, threadCWD(start)),
		}}
	}
	if !approvalNever(start.ApprovalPolicy) {
		_ = first.Close()
		return result, &CreateError{Phase: "thread/start", ThreadID: threadID, Err: &SafetyError{Detail: "thread/start 未应用禁止审批"}}
	}
	if start.Sandbox.Type != "readOnly" {
		_ = first.Close()
		return result, &CreateError{Phase: "thread/start", ThreadID: threadID, Err: &SafetyError{Detail: "thread/start 未应用只读沙箱"}}
	}

	watcher := first.watchThread(threadID)
	defer first.unwatch(watcher)
	turn, err := first.turnStart(ctx, turnStartParams{
		ThreadID:       threadID,
		CWD:            absCWD,
		Message:        req.Message,
		ApprovalPolicy: "never",
		SandboxPolicy:  map[string]any{"type": "readOnly", "networkAccess": false},
	})
	if err != nil {
		_ = first.Close()
		return result, &CreateError{Phase: "turn/start", ThreadID: threadID, Err: unsupportedFromRPC(err)}
	}
	if turn.Turn.ID == "" {
		_ = first.Close()
		return result, &CreateError{Phase: "turn/start", ThreadID: threadID, Err: &ProtocolError{Reason: "turn/start 未返回轮次 ID"}}
	}
	result.TurnID = turn.Turn.ID

	waitCtx, cancel := context.WithTimeout(ctx, turnTimeout)
	event, waitErr := watcher.wait(waitCtx, first, turn.Turn.ID)
	cancel()
	switch {
	case waitErr == nil:
		result.TurnStatus = event.Status
		result.FirstTurnCompleted = event.Status == "completed"
		result.TurnError = turnErrorText(event.Error)
	case errors.Is(waitErr, ErrTimeout) && ctx.Err() == nil:
		// The thread is still recoverable if the injected user message was
		// persisted before the model reply. Verification decides.
		result.TurnStatus = "timeout"
	default:
		_ = first.Close()
		return result, &CreateError{Phase: "turn_wait", ThreadID: threadID, Err: waitErr}
	}

	if err := first.Close(); err != nil {
		return result, &CreateError{Phase: "close", ThreadID: threadID, Err: err}
	}

	recoveryPath, err := c.verifyRecovery(ctx, threadID, absCWD, req.Message)
	if err != nil {
		result.NativePath = recoveryPathOr(result.NativePath, recoveryPath)
		return result, &CreateError{Phase: "verify", ThreadID: threadID, Err: err}
	}
	result.Recovered = true
	result.NativePath = recoveryPathOr(result.NativePath, recoveryPath)
	return result, nil
}

func (c *Client) verifyRecovery(ctx context.Context, threadID, cwd, message string) (string, error) {
	second, err := c.startProcess(ctx)
	if err != nil {
		return "", &RecoveryError{ThreadID: threadID, Detail: "无法启动验证用 app-server", Cause: err}
	}
	defer func() { _ = second.Close() }()
	if _, err := second.initialize(ctx, c.cfg.ClientVersion); err != nil {
		return "", &RecoveryError{ThreadID: threadID, Detail: "验证用 app-server 初始化失败", Cause: unsupportedFromRPC(err)}
	}

	resume, err := second.threadResume(ctx, threadResumeParams{
		ThreadID:       threadID,
		CWD:            cwd,
		ApprovalPolicy: "never",
		Sandbox:        "read-only",
	})
	if err != nil {
		if unsupported := unsupportedFromRPC(err); isUnsupported(unsupported) {
			return "", unsupported
		}
		var rpc *RPCError
		if errors.As(err, &rpc) && isMissingRollout(rpc.Message) {
			return "", &InjectionMissingError{ThreadID: threadID, Detail: "thread/resume 找不到目标线程的持久化记录：" + rpc.Message}
		}
		return "", &RecoveryError{ThreadID: threadID, Detail: "thread/resume 失败", Cause: err}
	}
	if resume.Thread.ID != threadID {
		return "", &RecoveryError{ThreadID: threadID, Detail: "thread/resume 返回了不同的线程 ID：" + resume.Thread.ID}
	}
	if !samePath(threadCWD(resume), cwd) {
		return "", &RecoveryError{ThreadID: threadID, Detail: fmt.Sprintf("thread/resume 返回了不同的工作目录：%s", threadCWD(resume))}
	}
	if !approvalNever(resume.ApprovalPolicy) || resume.Sandbox.Type != "readOnly" {
		return "", &RecoveryError{ThreadID: threadID, Detail: "thread/resume 未保持只读沙箱或禁止审批"}
	}

	found, err := second.historyContainsFirstUserMessage(ctx, threadID, message)
	if err != nil {
		return normalizeNativePath(resume.Thread.Path), &RecoveryError{ThreadID: threadID, Detail: "无法读取目标会话历史", Cause: err}
	}
	if !found {
		return normalizeNativePath(resume.Thread.Path), &InjectionMissingError{ThreadID: threadID, Detail: "目标会话历史中第一条用户消息不是注入消息"}
	}
	return normalizeNativePath(resume.Thread.Path), nil
}

func (p *process) historyContainsFirstUserMessage(ctx context.Context, threadID, message string) (bool, error) {
	params := map[string]any{
		"threadId":      threadID,
		"itemsView":     "full",
		"limit":         50,
		"sortDirection": "asc",
	}
	var cursor *string
	seen := map[string]bool{}
	for page := 0; page < 1000; page++ {
		if cursor != nil {
			params["cursor"] = *cursor
		} else {
			delete(params, "cursor")
		}
		raw, err := p.call(ctx, "thread/turns/list", params)
		if err != nil {
			return false, err
		}
		var result struct {
			Data []struct {
				Items []struct {
					Type    string `json:"type"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"items"`
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return false, &ProtocolError{Reason: "无法解析 thread/turns/list 响应", Detail: err.Error()}
		}
		for _, turn := range result.Data {
			for _, item := range turn.Items {
				if item.Type != "userMessage" {
					continue
				}
				var text strings.Builder
				for _, content := range item.Content {
					if content.Type == "text" {
						text.WriteString(content.Text)
					}
				}
				return sameInjectionText(text.String(), message), nil
			}
		}
		if result.NextCursor == nil || *result.NextCursor == "" {
			return false, nil
		}
		if seen[*result.NextCursor] {
			return false, &ProtocolError{Reason: "thread/turns/list 分页游标重复"}
		}
		seen[*result.NextCursor] = true
		cursor = result.NextCursor
	}
	return false, &ProtocolError{Reason: "thread/turns/list 分页未终止"}
}

type turnStartParams struct {
	ThreadID       string
	CWD            string
	Message        string
	ApprovalPolicy string
	SandboxPolicy  map[string]any
}

type jsonTurnStartParams struct {
	ThreadID       string              `json:"threadId"`
	CWD            string              `json:"cwd,omitempty"`
	Input          []map[string]string `json:"input"`
	ApprovalPolicy string              `json:"approvalPolicy"`
	SandboxPolicy  map[string]any      `json:"sandboxPolicy"`
}

type turnStartResult struct {
	Turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"turn"`
}

func (p *process) turnStart(ctx context.Context, params turnStartParams) (turnStartResult, error) {
	raw, err := p.call(ctx, "turn/start", jsonTurnStartParams{
		ThreadID:       params.ThreadID,
		CWD:            params.CWD,
		Input:          []map[string]string{{"type": "text", "text": params.Message}},
		ApprovalPolicy: params.ApprovalPolicy,
		SandboxPolicy:  params.SandboxPolicy,
	})
	if err != nil {
		return turnStartResult{}, err
	}
	var result turnStartResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return turnStartResult{}, &ProtocolError{Reason: "无法解析 turn/start 响应", Detail: err.Error()}
	}
	return result, nil
}

type threadResumeParams struct {
	ThreadID       string
	CWD            string
	ApprovalPolicy string
	Sandbox        string
}

type jsonThreadResumeParams struct {
	ThreadID       string `json:"threadId"`
	CWD            string `json:"cwd,omitempty"`
	ApprovalPolicy string `json:"approvalPolicy"`
	Sandbox        string `json:"sandbox"`
}

func (p *process) threadResume(ctx context.Context, params threadResumeParams) (threadStartResult, error) {
	raw, err := p.call(ctx, "thread/resume", jsonThreadResumeParams{
		ThreadID:       params.ThreadID,
		CWD:            params.CWD,
		ApprovalPolicy: params.ApprovalPolicy,
		Sandbox:        params.Sandbox,
	})
	if err != nil {
		return threadStartResult{}, err
	}
	var result threadStartResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return threadStartResult{}, &ProtocolError{Reason: "无法解析 thread/resume 响应", Detail: err.Error()}
	}
	return result, nil
}

func threadCWD(result threadStartResult) string {
	if result.Thread.CWD != "" {
		return result.Thread.CWD
	}
	return result.CWD
}

func approvalNever(raw json.RawMessage) bool {
	var value string
	return json.Unmarshal(raw, &value) == nil && value == "never"
}

func sameInjectionText(text, message string) bool {
	return text == message || strings.TrimRight(text, "\r\n") == strings.TrimRight(message, "\r\n")
}

func turnErrorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var turnError struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &turnError) == nil {
		return turnError.Message
	}
	return string(raw)
}

func isMissingRollout(message string) bool {
	message = strings.ToLower(message)
	return strings.Contains(message, "no rollout found") || strings.Contains(message, "thread not loaded")
}

func recoveryPathOr(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

func normalizeNativePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		switch {
		case strings.HasPrefix(path, `\\?\UNC\`):
			path = `\\` + path[len(`\\?\UNC\`):]
		case strings.HasPrefix(path, `\\?\`):
			path = path[len(`\\?\`):]
		}
	}
	return filepath.Clean(path)
}

func samePath(a, b string) bool {
	a = normalizeNativePath(a)
	b = normalizeNativePath(b)
	if a == "" || b == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
