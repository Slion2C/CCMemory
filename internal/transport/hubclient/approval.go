package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"agentrepo/internal/sessions"
)

// approvalMaxResponse bounds one approval body read from the Hub. The Hub may
// return 50 prompts, each carrying up to 64 KiB of detail, so a 256 KiB cap would
// make a legitimate list undecodable and stall every decision behind it. The
// decoder streams, so the cap costs nothing when the payload is small.
const approvalMaxResponse = 8 << 20

// CreateApproval uploads one pending prompt. The Hub derives the device, run and
// session identity, so the body cannot move a prompt to another Run.
func (c *ControlClient) CreateApproval(ctx context.Context, token, sessionKey string, request sessions.ApprovalRequest) (sessions.ApprovalRequest, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	return c.approvalCall(ctx, token, http.MethodPost, "/api/hub/executions/"+sessionKey+"/approvals", body)
}

// ListApprovals returns the session's prompts. The Runner uses it to pick up
// decisions and to reconcile after a lost response.
func (c *ControlClient) ListApprovals(ctx context.Context, token, sessionKey string) ([]sessions.ApprovalRequest, error) {
	url, err := apiURL(c.HubURL, "/api/hub/executions/"+sessionKey+"/approvals")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := controlClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return nil, sessions.ErrApprovalForbidden
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("读取审批失败（HTTP %d）", res.StatusCode)
	}
	var payload struct {
		Approvals []sessions.ApprovalRequest `json:"approvals"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, approvalMaxResponse)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Approvals, nil
}

// ConfirmApproval reports whether the Agent consumed a decision. The Hub records
// it only for the owning Runner, so a phone cannot claim its own answer landed.
func (c *ControlClient) ConfirmApproval(ctx context.Context, token, sessionKey, id, decision string, consumed bool, errorCode string) (sessions.ApprovalRequest, error) {
	body, err := json.Marshal(map[string]any{"decision": decision, "consumed": consumed, "errorCode": errorCode})
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	return c.approvalCall(ctx, token, http.MethodPost, "/api/hub/executions/"+sessionKey+"/approvals/"+id+"/confirm", body)
}

func (c *ControlClient) approvalCall(ctx context.Context, token, method, path string, body []byte) (sessions.ApprovalRequest, error) {
	url, err := apiURL(c.HubURL, path)
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := controlClient.Do(req)
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, approvalMaxResponse))
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	if res.StatusCode != http.StatusOK {
		switch res.StatusCode {
		case http.StatusBadRequest:
			// The Hub refused the prompt itself. The Runner must skip it and keep
			// processing the other decisions instead of aborting the whole pass.
			return sessions.ApprovalRequest{}, sessions.ErrApprovalInvalid
		case http.StatusConflict:
			return sessions.ApprovalRequest{}, sessions.ErrApprovalConflict
		case http.StatusGone:
			return sessions.ApprovalRequest{}, sessions.ErrApprovalExpired
		case http.StatusForbidden, http.StatusUnauthorized:
			return sessions.ApprovalRequest{}, sessions.ErrApprovalForbidden
		case http.StatusNotFound:
			return sessions.ApprovalRequest{}, sessions.ErrApprovalMissing
		}
		return sessions.ApprovalRequest{}, fmt.Errorf("审批请求失败（HTTP %d）", res.StatusCode)
	}
	var out sessions.ApprovalRequest
	if err := json.Unmarshal(raw, &out); err != nil {
		return sessions.ApprovalRequest{}, err
	}
	return out, nil
}
