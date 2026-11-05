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

// ProtocolLivePublish sends one live.publish batch and returns its receipt.
// A receipt is an acknowledgement of a validated batch, not canonical history.
func (c *ControlClient) ProtocolLivePublish(ctx context.Context, token string, q lineage.Request) (lineage.LiveReceipt, error) {
	if (q.Action != "live.publish" && q.Action != "history.live.publish") || q.Live == nil {
		return lineage.LiveReceipt{}, lineage.ErrConflict
	}
	result, err := c.ProtocolAction(ctx, token, q)
	if err != nil {
		return lineage.LiveReceipt{}, err
	}
	if result.Live == nil {
		return lineage.LiveReceipt{}, lineage.ErrLiveReceipt
	}
	return *result.Live, nil
}

func (c *ControlClient) ProtocolLiveItems(ctx context.Context, token, id, kind string, after int64, limit int) (lineage.LivePage, error) {
	var page lineage.LivePage
	path := "/api/hub/protocol/lineages/" + url.PathEscape(id) + "/live/" + url.PathEscape(kind) +
		"?after=" + strconv.FormatInt(after, 10) + "&limit=" + strconv.Itoa(limit)
	err := c.executionRequest(ctx, token, "GET", path, nil, &page)
	return page, err
}

func (c *ControlClient) ProtocolLiveSearch(ctx context.Context, token, id, query string, limit int) (lineage.LiveSearch, error) {
	var out lineage.LiveSearch
	path := "/api/hub/protocol/lineages/" + url.PathEscape(id) + "/live/search?q=" + url.QueryEscape(query) +
		"&limit=" + strconv.Itoa(limit)
	err := c.executionRequest(ctx, token, "GET", path, nil, &out)
	return out, err
}
