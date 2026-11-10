package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"agentrepo/internal/auth"
	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

// remoteChatInput uses the same outbound Runner relay and worker PTY as the
// remote terminal. It never queues text for a replacement run.
func (s *Server) remoteChatInput(w http.ResponseWriter, r *http.Request) {
	if s.Executions == nil {
		fail(w, 404, "接口不存在")
		return
	}
	p, _ := auth.PrincipalFrom(r.Context())
	e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
	if err != nil || !s.remoteAllowed(e, p) {
		denyRepo(w)
		return
	}
	var body struct {
		ID    string `json:"id"`
		Kind  string `json:"kind"`
		Text  string `json:"text"`
		RunID string `json:"runId"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.ID) == "" || len(body.ID) > 128 || (body.Kind != "prompt" && body.Kind != "interrupt") {
		fail(w, 400, "输入请求无效")
		return
	}
	if body.Kind == "prompt" {
		body.Text = strings.TrimRight(stripControlBytes(strings.ReplaceAll(strings.ReplaceAll(body.Text, "\r\n", "\n"), "\r", "\n")), "\n")
		if strings.TrimSpace(body.Text) == "" || len(body.Text) > inputPromptBytes {
			fail(w, 400, "发送内容必须在 1 到 60 KiB 之间")
			return
		}
	} else {
		body.Text = ""
	}
	run := e.Runs[e.CurrentRun]
	if body.RunID == "" || body.RunID != e.CurrentRun || (run.State != sessions.RunRunning && run.State != "initializing") {
		executionError(w, sessions.ErrExecutionFenced)
		return
	}
	s.relayMu.Lock()
	rr := s.relays[e.Key]
	s.relayMu.Unlock()
	if rr == nil {
		fail(w, 409, "Runner 终端尚未连接，请稍后重试")
		return
	}
	if rr.claim.RunID != body.RunID || e.Fence(rr.claim, false) != nil {
		executionError(w, sessions.ErrExecutionFenced)
		return
	}
	random := make([]byte, 16)
	if _, err = rand.Read(random); err != nil {
		fail(w, 500, "无法创建输入请求")
		return
	}
	id := hex.EncodeToString(random)
	// A chat send temporarily owns the same execution input lease used by the
	// browser terminal. An active terminal writer must release it first.
	if e.InputHolder != "" {
		fail(w, 409, "终端正在使用输入，请关闭终端输入后重试")
		return
	}
	owned, err := s.Executions.Apply(r.Context(), e.Key, sessions.ExecutionRequest{Action: "input", Claim: rr.claim, InputHolder: id, InputVersion: e.InputVersion})
	if err != nil {
		executionError(w, err)
		return
	}
	defer func() {
		latest, err := s.Executions.Get(context.Background(), e.Key)
		if err == nil && latest.InputHolder == id {
			_, _ = s.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "input", Claim: rr.claim, InputVersion: latest.InputVersion})
		}
		s.broadcastRemoteMode(rr)
	}()
	ch := make(chan wire.ChatInputFrame, 1)
	s.relayMu.Lock()
	if s.relays[e.Key] != rr {
		s.relayMu.Unlock()
		executionError(w, sessions.ErrExecutionFenced)
		return
	}
	if rr.chat == nil {
		rr.chat = map[string]chan wire.ChatInputFrame{}
	}
	rr.chat[id] = ch
	s.relayMu.Unlock()
	defer func() { s.relayMu.Lock(); delete(rr.chat, id); s.relayMu.Unlock() }()
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	frame := wire.ChatInputFrame{Type: wire.FrameChatInput, ID: id, InputID: body.ID, Kind: body.Kind, Text: body.Text}
	err = s.Executions.Control(ctx, e.Key, sessions.ExecutionRequest{Claim: rr.claim, InputHolder: id, InputVersion: owned.InputVersion}, func() error {
		rr.upWriteMu.Lock()
		defer rr.upWriteMu.Unlock()
		return remoteWrite(ctx, rr.up, remoteFrame{websocket.MessageText, wire.Encode(frame)})
	})
	if err != nil {
		fail(w, 409, "输入未获确认，请保留请求标识重试")
		return
	}
	select {
	case reply := <-ch:
		latest, err := s.Executions.Get(r.Context(), e.Key)
		if err != nil || latest.Fence(rr.claim, false) != nil {
			executionError(w, sessions.ErrExecutionFenced)
			return
		}
		if reply.Status == http.StatusNoContent {
			response(w, map[string]bool{"ok": true})
			return
		}
		status := reply.Status
		if status != 400 {
			status = 409
		}
		message := reply.Error
		if message == "" {
			message = "终端输入未获确认，请切换终端检查"
		}
		fail(w, status, message)
	case <-ctx.Done():
		fail(w, 409, "输入投递结果未知，请使用同一请求标识重试，勿向其他运行重发")
	}
}
