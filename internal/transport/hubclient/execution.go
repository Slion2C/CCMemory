package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"agentrepo/internal/handoff"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func (c *ControlClient) Projects(ctx context.Context, token string) (lineage.WorkspaceCatalog, error) {
	var out lineage.WorkspaceCatalog
	err := c.executionRequest(ctx, token, "GET", "/api/hub/projects", nil, &out)
	return out, err
}
func (c *ControlClient) ReportWorkspaces(ctx context.Context, token string, rt lineage.Runtime, ws []lineage.ProjectWorkspace) error {
	return c.executionRequest(ctx, token, "POST", "/api/hub/projects/observations", struct {
		Runtime    lineage.Runtime            `json:"runtime"`
		Workspaces []lineage.ProjectWorkspace `json:"workspaces"`
	}{rt, ws}, nil)
}

func (c *ControlClient) executionRequest(ctx context.Context, token, method, path string, body any, out any) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	requestPath, err := url.ParseRequestURI(path)
	if err != nil {
		return err
	}
	endpoint, err := apiURL(c.HubURL, requestPath.Path)
	if err != nil {
		return err
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	endpointURL.RawPath, endpointURL.RawQuery = requestPath.RawPath, requestPath.RawQuery
	endpoint = endpointURL.String()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := hubHTTP(controlClient).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if strings.HasPrefix(path, "/api/hub/protocol/") && res.StatusCode != 200 {
		if res.StatusCode == 401 {
			return runner.ErrUnauthorized
		}
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body)
		for _, known := range []error{lineage.ErrFenced, lineage.ErrMissing, lineage.ErrForbidden, lineage.ErrConflict, lineage.ErrCheckpointLag, lineage.ErrCheckpointUnverified, lineage.ErrRecoveryConfirmation, lineage.ErrUnsupported, lineage.ErrTransportPolicy, lineage.ErrRemoteControl} {
			if body.Error == known.Error() {
				return known
			}
		}
		return fmt.Errorf("执行协议请求失败（HTTP %d）", res.StatusCode)
	}
	if res.Header.Get("X-AgentRepo-Fenced") == "stop" {
		return sessions.ErrExecutionFenced
	}
	if res.StatusCode == 401 {
		return runner.ErrUnauthorized
	}
	// A deleted handoff answers 404. The source Runner must see the typed
	// sentinel so it can treat the local cut as terminal; a generic HTTP error
	// would make every cleanup poll fail forever.
	if res.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "/api/hub/handoffs/") {
		return handoff.ErrNotFound
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("执行请求被拒绝（HTTP %d）", res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}
func (c *ControlClient) Executions(ctx context.Context, token string) ([]sessions.ExecutionView, error) {
	var out []sessions.ExecutionView
	err := c.executionRequest(ctx, token, "GET", "/api/hub/executions", nil, &out)
	return out, err
}
func (c *ControlClient) UpdateExecution(ctx context.Context, token, key string, q sessions.ExecutionRequest) (sessions.ExecutionView, error) {
	var out sessions.ExecutionView
	err := c.executionRequest(ctx, token, "POST", "/api/hub/executions/"+url.PathEscape(key), q, &out)
	return out, err
}
