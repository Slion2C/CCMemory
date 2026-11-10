package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/terminal"
)

// deliverChatInput never opens a new terminal. The bound relay endpoint is the
// very worker used by keyboard input, with durable-for-worker-life receipts.
func deliverChatInput(ctx context.Context, ep terminal.WorkerEndpoint, runID string, q wire.ChatInputFrame) wire.ChatInputFrame {
	reply := wire.ChatInputFrame{Type: wire.FrameChatResult, ID: q.ID, Status: 409}
	if q.InputID == "" || len(q.InputID) > 128 || (q.Kind != "prompt" && q.Kind != "interrupt") {
		reply.Status = 400
		reply.Error = "输入请求无效"
		return reply
	}
	// Scope stable IDs to the run, preventing accidental collisions with queued
	// input and ensuring retry can only deduplicate within this worker/run.
	sum := sha256.Sum256([]byte(runID + "\x00" + q.InputID))
	payload, _ := json.Marshal(struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
		Text string `json:"text"`
	}{"chat-" + hex.EncodeToString(sum[:]), q.Kind, q.Text})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+ep.Address+"/input", bytes.NewReader(payload))
	if err != nil {
		reply.Error = "无法连接实时终端"
		return reply
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		reply.Error = "输入投递结果未知，请使用同一请求标识重试"
		return reply
	}
	defer resp.Body.Close()
	reply.Status = resp.StatusCode
	if resp.StatusCode == 409 {
		reply.Error = "终端输入繁忙、已暂停或正在等待审批，请切换到终端处理后重试"
	}
	if resp.StatusCode == 400 {
		reply.Error = "终端拒绝了无效输入"
	}
	return reply
}
