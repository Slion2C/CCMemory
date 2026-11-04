package hubclient

import (
	"context"
	"net/url"
	"strconv"

	"agentrepo/internal/sessions/lineage"
)

// ProtocolAction is the explicit ADR-0003 client surface. It does not silently
// convert legacy RunClaim requests or infer session acquisition from PTY start.
func (c *ControlClient) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	var result lineage.Result
	err := c.executionRequest(ctx, token, "POST", "/api/hub/protocol/actions", q, &result)
	return result, err
}

func (c *ControlClient) ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error) {
	var out lineage.Snapshot
	err := c.executionRequest(ctx, token, "GET", "/api/hub/protocol/snapshot", nil, &out)
	return out, err
}

func (c *ControlClient) ProtocolState(ctx context.Context, token, id string) (lineage.State, error) {
	var result lineage.State
	err := c.executionRequest(ctx, token, "GET", "/api/hub/protocol/lineages/"+url.PathEscape(id), nil, &result)
	return result, err
}

func (c *ControlClient) ProtocolHistory(ctx context.Context, token, id string, after int64) (lineage.HistoryPage, error) {
	var result lineage.HistoryPage
	err := c.executionRequest(ctx, token, "GET", "/api/hub/protocol/lineages/"+url.PathEscape(id)+"/history?after="+strconv.FormatInt(after, 10), nil, &result)
	return result, err
}
