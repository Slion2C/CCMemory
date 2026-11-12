package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	sessions "agentrepo/internal/sessions"
	terminal "agentrepo/internal/terminal"
)

const (
	// inputPromptBytes bounds one GUI prompt. It is below the worker's own
	// 64 KiB envelope so the bracketed-paste wrapper always fits.
	inputPromptBytes = 60 << 10
	// bracketOpen and bracketClose are the Bracketed Paste markers both TUIs
	// understand; without them a multi-line prompt would be submitted line by
	// line, or eaten by the TUI's own key handling.
	bracketOpen  = "\x1b[200~"
	bracketClose = "\x1b[201~"
	// interrupt is the single byte a TUI reads as Ctrl+C.
	interrupt = "\x03"
	// promptSubmit is carriage return, which is what a TUI reads as Enter.
	promptSubmit = "\r"
)

// GUIInputRequest is the body of the managed input endpoint. ID is the client's
// idempotency key: a retry with the same ID and the same text is a no-op.
type GUIInputRequest struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	Text             string `json:"text,omitempty"`
	InputHolder      string `json:"inputHolder,omitempty"`
	ExpectedHeadHash string `json:"expectedHeadHash,omitempty"`
	SessionKey       string `json:"sessionKey,omitempty"`
}

// terminalInput writes one GUI-originated keystroke sequence into the launch's
// PTY. It never guesses a TUI menu: an Agent waiting for a permission answer
// makes a plain prompt a 409 that points the operator back at the terminal.
func (s *Server) terminalInput(w http.ResponseWriter, r *http.Request) {
	if s.Terminal == nil {
		fail(w, http.StatusInternalServerError, "终端功能未启用")
		return
	}
	if !s.allowTerminal(w, r) {
		return
	}
	var body GUIInputRequest
	if !readJSON(w, r, &body) {
		return
	}
	body.ID = strings.TrimSpace(body.ID)
	if body.ID == "" || len(body.ID) > 128 {
		fail(w, http.StatusBadRequest, "缺少幂等 ID（请求体需要 id）")
		return
	}
	kind := strings.TrimSpace(body.Kind)
	if kind == "" {
		kind = "prompt"
	}
	launch, ok := s.launchByID(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, "找不到终端启动记录，请刷新后重试")
		return
	}
	if body.SessionKey != "" && (launch.Key != body.SessionKey || strings.HasPrefix(launch.Key, "new-")) {
		fail(w, http.StatusConflict, "对话与终端尚未绑定到同一个原生会话，请切到终端确认")
		return
	}
	if launch.Status != terminal.StatusRunning {
		fail(w, http.StatusConflict, "终端尚未就绪或已退出，请重新打开会话")
		return
	}

	var payload string
	switch kind {
	case "prompt":
		text := strings.TrimRight(body.Text, "\n")
		if strings.TrimSpace(text) == "" {
			fail(w, http.StatusBadRequest, "输入内容不能为空")
			return
		}
		if len(text) > inputPromptBytes {
			fail(w, http.StatusBadRequest, "输入内容过长，请分批发送")
			return
		}
		if launch.Key == "" || strings.HasPrefix(launch.Key, "new-") {
			fail(w, http.StatusConflict, "原生会话尚未绑定，请先在终端中操作")
			return
		}
		if body.ExpectedHeadHash != "" {
			session, found, err := s.directory().Get(launch.Key)
			if err != nil || !found || s.Streams == nil {
				fail(w, http.StatusConflict, "无法校验当前原生会话，请重新打开对话")
				return
			}
			stream, err := s.Streams.OpenStream(session, 1)
			if err != nil {
				fail(w, http.StatusConflict, "无法校验当前原生会话")
				return
			}
			frame, ready, err := stream.Next(r.Context())
			_ = stream.Close()
			if err != nil || !ready || frame.FileHeadHash != body.ExpectedHeadHash {
				fail(w, http.StatusConflict, "原生会话已变化，请刷新后重试")
				return
			}
		}
		if state := s.launchActivity(launch); state == sessions.TurnAwaitingApproval || state == sessions.TurnAwaitingInput {
			// The fence the whole design depends on: a permission prompt is a
			// TUI selector whose state lives only in the terminal's screen.
			fail(w, http.StatusConflict, "Agent 正在等待终端权限确认，请切到终端处理或先中断当前回合")
			return
		}
		payload = bracketedPrompt(text)
	case "interrupt":
		payload = interrupt
	default:
		fail(w, http.StatusBadRequest, fmt.Sprintf("不支持的输入类型：%s", kind))
		return
	}

	endpoint, err := s.Terminal.Endpoint(launch.ID)
	if err != nil {
		if message, ok := terminal.UserMessage(err); ok {
			fail(w, http.StatusConflict, message)
			return
		}
		fail(w, http.StatusConflict, "终端不可写："+err.Error())
		return
	}
	if err := postWorkerInput(r.Context(), endpoint, body.ID, payload, strings.TrimSpace(body.InputHolder)); err != nil {
		fail(w, http.StatusConflict, "终端暂时无法接收输入："+err.Error())
		return
	}
	s.notifyChange("launches")
	response(w, map[string]string{"status": "accepted", "id": body.ID, "kind": kind})
}

// launchByID returns the current state of one launch.
func (s *Server) launchByID(id string) (terminal.Launch, bool) {
	if s.Terminal == nil || id == "" {
		return terminal.Launch{}, false
	}
	for _, launch := range s.bindLaunches(nil, s.Terminal.States()) {
		if launch.ID == id {
			return launch, true
		}
	}
	return terminal.Launch{}, false
}

// launchActivity derives the current turn state of a launch's bound session.
func (s *Server) launchActivity(launch terminal.Launch) sessions.TurnState {
	if s.Activity == nil || launch.Key == "" {
		return ""
	}
	session, found, err := s.directory().Get(launch.Key)
	if err != nil || !found {
		return ""
	}
	state, err := s.Activity.TurnState(session)
	if err != nil {
		return ""
	}
	return state
}

// bracketedPrompt wraps a multi-line prompt so the TUI inserts it as one paste
// and submits it once. Control bytes are stripped so a pasted escape sequence
// cannot drive the TUI on its own.
func bracketedPrompt(text string) string {
	return bracketOpen + stripControlBytes(text) + bracketClose + promptSubmit
}

// stripControlBytes keeps newlines and tabs and removes every other C0/C1
// control character, including a pasted ESC.
func stripControlBytes(text string) string {
	var builder strings.Builder
	builder.Grow(len(text))
	for _, r := range text {
		switch {
		case r == '\n' || r == '\t':
			builder.WriteRune(r)
		case r < 0x20, r == 0x7f:
			continue
		case r >= 0x80 && r <= 0x9f:
			continue
		default:
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

// postWorkerInput sends the bytes to the worker's loopback input endpoint. The
// worker keeps the only PTY handle and its own write lock; this call never
// touches the Agent process directly.
func postWorkerInput(ctx context.Context, endpoint terminal.WorkerEndpoint, id, text, inputHolder string) error {
	body, err := json.Marshal(struct {
		ID          string `json:"id"`
		Text        string `json:"text"`
		Managed     bool   `json:"managed"`
		InputHolder string `json:"inputHolder,omitempty"`
	}{id, text, true, inputHolder})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+endpoint.Address+"/input", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+endpoint.Token)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(request)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		if message := strings.TrimSpace(string(detail)); message != "" {
			return fmt.Errorf("%s", message)
		}
		return fmt.Errorf("终端正忙或输入结果未知（HTTP %d）", resp.StatusCode)
	}
	return fmt.Errorf("终端拒绝了输入（HTTP %d）", resp.StatusCode)
}
