package hubclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// ProtocolAction is the explicit ADR-0003 client surface. It does not silently
// convert legacy RunClaim requests or infer session acquisition from PTY start.
func (c *ControlClient) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	var result lineage.Result
	err := c.executionRequest(ctx, token, "POST", "/api/hub/protocol/actions", q, &result)
	return result, err
}

// ProtocolSnapshot reads the caller's whole Hub state. The client keeps the last
// successful body and sends a conditional request, so an unchanged Hub answers
// 304 with no body while its Runner idles. A 304 is re-decoded from the cached
// bytes into a fresh value, so a caller that mutates the result cannot corrupt
// the cache.
//
// snapshotMu only guards the cached etag/body; it is never held across the HTTP
// request, because one half-open tailnet connection would otherwise block every
// other snapshot reader in the Runner.
func (c *ControlClient) ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error) {
	tokenDigest := sha256.Sum256([]byte(token))
	c.snapshotMu.Lock()
	conditional := c.snapshotETag != "" && c.snapshotToken == tokenDigest
	etag := c.snapshotETag
	c.snapshotMu.Unlock()
	endpoint, err := apiURL(c.HubURL, "/api/hub/protocol/snapshot")
	if err != nil {
		return lineage.Snapshot{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return lineage.Snapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if conditional {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := hubHTTP(controlClient).Do(req)
	if err != nil {
		return lineage.Snapshot{}, err
	}
	defer res.Body.Close()
	var data []byte
	switch res.StatusCode {
	case http.StatusNotModified:
		c.snapshotMu.Lock()
		cached := c.snapshotRaw
		c.snapshotMu.Unlock()
		if len(cached) == 0 {
			return lineage.Snapshot{}, fmt.Errorf("协议快照返回 304，但没有可用的本地缓存")
		}
		data = cached
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		if err != nil {
			return lineage.Snapshot{}, err
		}
		data = body
	case http.StatusUnauthorized:
		return lineage.Snapshot{}, runner.ErrUnauthorized
	default:
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body)
		for _, known := range []error{lineage.ErrForbidden, lineage.ErrMissing, lineage.ErrUnsupported} {
			if body.Error == known.Error() {
				return lineage.Snapshot{}, known
			}
		}
		return lineage.Snapshot{}, fmt.Errorf("读取协议快照失败（HTTP %d）", res.StatusCode)
	}
	var out lineage.Snapshot
	if err := json.Unmarshal(data, &out); err != nil {
		return lineage.Snapshot{}, err
	}
	if res.StatusCode == http.StatusOK {
		c.snapshotMu.Lock()
		c.snapshotToken, c.snapshotETag = tokenDigest, res.Header.Get("ETag")
		c.snapshotRaw = append([]byte(nil), data...)
		c.snapshotMu.Unlock()
	}
	return out, nil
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
