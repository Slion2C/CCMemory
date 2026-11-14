package appserver

import (
	"agentrepo/internal/platform/pathidentity"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ResumeTurnRequest resumes one persisted thread and starts a single read-only
// turn. It is used by the source device to run the handoff summary inside an
// isolated CODEX_HOME restored from the handoff cut.
type ResumeTurnRequest struct {
	ThreadID    string
	CWD         string
	Message     string
	TurnTimeout time.Duration
}

// ResumeTurnResult reports the turn outcome and the last assistant text found
// in the persisted history. Text is filled whenever the server produced an
// assistant message, even when the turn itself timed out; an empty Text with a
// completed turn means the model produced no usable answer.
type ResumeTurnResult struct {
	TurnID     string
	TurnStatus string
	Text       string
}

// ResumeTurn resumes an existing thread with the same safety envelope as
// target creation: read-only sandbox, no approvals. Server-initiated requests
// are declined by the shared client. A timeout is still useful when the
// assistant answer was already persisted, so the caller receives the text and
// a "timeout" status instead of an error in that case.
func (c *Client) ResumeTurn(ctx context.Context, req ResumeTurnRequest) (ResumeTurnResult, error) {
	absCWD, err := probeCWD(req.CWD)
	if err != nil {
		return ResumeTurnResult{}, &ProtocolError{Reason: "摘要工作目录无效", Detail: err.Error()}
	}
	if strings.TrimSpace(req.ThreadID) == "" {
		return ResumeTurnResult{}, &ProtocolError{Reason: "摘要缺少源会话 ID"}
	}
	if strings.TrimSpace(req.Message) == "" {
		return ResumeTurnResult{}, &ProtocolError{Reason: "摘要指令为空"}
	}
	turnTimeout := req.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = c.cfg.TurnTimeout
	}

	p, err := c.startProcess(ctx)
	if err != nil {
		return ResumeTurnResult{}, &StartError{Detail: "启动摘要用 app-server 失败", Cause: err}
	}
	initialized := false
	defer func() {
		if !initialized {
			_ = p.Close()
		}
	}()
	if _, err := p.initialize(ctx, c.cfg.ClientVersion); err != nil {
		return ResumeTurnResult{}, &ProtocolError{Reason: "摘要用 app-server 初始化失败", Detail: err.Error()}
	}

	resume, err := p.threadResume(ctx, threadResumeParams{
		ThreadID:       req.ThreadID,
		CWD:            absCWD,
		ApprovalPolicy: "never",
		Sandbox:        "read-only",
	})
	if err != nil {
		return ResumeTurnResult{}, err
	}
	if resume.Thread.ID != req.ThreadID {
		return ResumeTurnResult{}, &ProtocolError{Reason: "thread/resume 返回了不同的线程 ID", Detail: resume.Thread.ID}
	}
	if !pathidentity.SameNative(threadCWD(resume), absCWD) {
		return ResumeTurnResult{}, &ProtocolError{
			Reason: "thread/resume 返回了不同的工作目录",
			Detail: fmt.Sprintf("请求 %s，返回 %s", absCWD, threadCWD(resume)),
		}
	}
	if !approvalNever(resume.ApprovalPolicy) || resume.Sandbox.Type != "readOnly" {
		return ResumeTurnResult{}, &SafetyError{Detail: "thread/resume 未保持只读沙箱或禁止审批"}
	}

	watcher := p.watchThread(req.ThreadID)
	defer p.unwatch(watcher)
	turn, err := p.turnStart(ctx, turnStartParams{
		ThreadID:       req.ThreadID,
		CWD:            absCWD,
		Message:        req.Message,
		ApprovalPolicy: "never",
		SandboxPolicy:  map[string]any{"type": "readOnly", "networkAccess": false},
	})
	if err != nil {
		return ResumeTurnResult{}, err
	}
	if turn.Turn.ID == "" {
		return ResumeTurnResult{}, &ProtocolError{Reason: "turn/start 未返回轮次 ID"}
	}
	result := ResumeTurnResult{TurnID: turn.Turn.ID}

	waitCtx, cancel := context.WithTimeout(ctx, turnTimeout)
	event, waitErr := watcher.wait(waitCtx, p, turn.Turn.ID)
	cancel()
	switch {
	case waitErr == nil:
		result.TurnStatus = event.Status
	case errors.Is(waitErr, ErrTimeout) && ctx.Err() == nil:
		// The answer may already be persisted even though the completion
		// notification never arrived. Verification below decides.
		result.TurnStatus = "timeout"
	default:
		return ResumeTurnResult{}, waitErr
	}

	text, readErr := p.lastAssistantText(ctx, req.ThreadID, turn.Turn.ID)
	if closeErr := p.Close(); closeErr != nil && readErr == nil {
		return result, closeErr
	}
	initialized = true
	if readErr != nil {
		return result, readErr
	}
	result.Text = text
	if waitErr != nil && strings.TrimSpace(text) == "" {
		return result, waitErr
	}
	return result, nil
}

// lastAssistantText paginates thread/turns/list in ascending order and returns
// the last assistant message text of one turn. Restricting the read to the
// turn this call started matters after a timeout: a prior turn's answer must
// never be mistaken for the summary the model did not produce. It never trusts
// in-memory state: the value comes from the persisted thread history the same
// way creation verification reads it.
func (p *process) lastAssistantText(ctx context.Context, threadID, turnID string) (string, error) {
	params := map[string]any{
		"threadId":      threadID,
		"itemsView":     "full",
		"limit":         50,
		"sortDirection": "asc",
	}
	var cursor *string
	seen := map[string]bool{}
	last := ""
	for page := 0; page < 1000; page++ {
		if cursor != nil {
			params["cursor"] = *cursor
		} else {
			delete(params, "cursor")
		}
		raw, err := p.call(ctx, "thread/turns/list", params)
		if err != nil {
			return last, err
		}
		var result struct {
			Data []struct {
				ID    string       `json:"id"`
				Items []threadItem `json:"items"`
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return last, &ProtocolError{Reason: "无法解析 thread/turns/list 响应", Detail: err.Error()}
		}
		for _, turn := range result.Data {
			if turn.ID != turnID {
				continue
			}
			for _, item := range turn.Items {
				if message, ok := item.assistantText(); ok {
					last = message
				}
			}
		}
		if result.NextCursor == nil || *result.NextCursor == "" {
			return last, nil
		}
		if seen[*result.NextCursor] {
			return last, &ProtocolError{Reason: "thread/turns/list 分页游标重复"}
		}
		seen[*result.NextCursor] = true
		cursor = result.NextCursor
	}
	return last, &ProtocolError{Reason: "thread/turns/list 分页未终止"}
}

type threadItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Text    string          `json:"text"`
	Content []threadContent `json:"content"`
}

type threadContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// assistantText extracts the assistant text of one thread item. Current
// app-servers name it agentMessage; older builds used message with an explicit
// assistant role.
func (item threadItem) assistantText() (string, bool) {
	switch item.Type {
	case "agentMessage", "assistantMessage":
	case "message":
		if item.Role != "assistant" {
			return "", false
		}
	default:
		return "", false
	}
	parts := make([]string, 0, len(item.Content))
	for _, content := range item.Content {
		if content.Text != "" {
			parts = append(parts, content.Text)
		}
	}
	if len(parts) == 0 {
		text := strings.TrimSpace(item.Text)
		return text, text != ""
	}
	return strings.Join(parts, "\n"), true
}
