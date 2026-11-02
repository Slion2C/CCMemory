package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

func (c *ControlClient) executionRequest(ctx context.Context, token, method, path string, body any, out any) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	endpoint, err := apiURL(c.HubURL, path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := controlClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.Header.Get("X-AgentRepo-Fenced") == "stop" {
		return sessions.ErrExecutionFenced
	}
	if res.StatusCode == 401 {
		return runner.ErrUnauthorized
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("执行请求被拒绝（HTTP %d）", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}
func (c *ControlClient) Executions(ctx context.Context, token string) ([]sessions.Execution, error) {
	var out []sessions.Execution
	err := c.executionRequest(ctx, token, "GET", "/api/hub/executions", nil, &out)
	return out, err
}
func (c *ControlClient) UpdateExecution(ctx context.Context, token, key string, q sessions.ExecutionRequest) (sessions.Execution, error) {
	var out sessions.Execution
	err := c.executionRequest(ctx, token, "POST", "/api/hub/executions/"+url.PathEscape(key), q, &out)
	return out, err
}
