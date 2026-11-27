package hubclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"agentrepo/internal/handoff"
	"agentrepo/internal/runner"
)

// maxSummaryResponseBytes bounds one HandoffSummary JSON body. The summary body
// itself is at most handoff.MaxSummaryBytes, but JSON string escaping can roughly
// double it (a control byte becomes a six-byte escape) and the metadata wrapper
// adds a little. The shared executionRequest reader uses 8 MiB and truncated
// legitimate summaries at the maximum size.
const maxSummaryResponseBytes = handoff.MaxSummaryBytes*2 + 64<<10

// HandoffAssignments returns the active handoffs this device holds a role in.
func (c *ControlClient) HandoffAssignments(ctx context.Context, token string) ([]handoff.DeviceAssignment, error) {
	var out []handoff.DeviceAssignment
	err := c.executionRequest(ctx, token, "GET", "/api/hub/handoffs/assigned", nil, &out)
	return out, err
}

// Handoff reads one handoff this device holds a role in. The source device
// uses the terminal status to remove its local cut snapshot.
func (c *ControlClient) Handoff(ctx context.Context, token, id string) (handoff.Record, error) {
	var out handoff.Record
	err := c.executionRequest(ctx, token, "GET", "/api/hub/handoffs/"+url.PathEscape(id)+"/status", nil, &out)
	return out, err
}

// ReportHandoffPreflight submits one side's preflight result and returns the
// resulting record. The call is idempotent for an unchanged report.
func (c *ControlClient) ReportHandoffPreflight(ctx context.Context, token, id string, report handoff.PreflightReport) (handoff.Record, error) {
	var out handoff.Record
	err := c.executionRequest(ctx, token, "POST", "/api/hub/handoffs/"+url.PathEscape(id), struct {
		Action string                  `json:"action"`
		Report handoff.PreflightReport `json:"report"`
	}{Action: "preflight_report", Report: report}, &out)
	return out, err
}

// ReportHandoffStop submits the source stop proof and cut metadata.
func (c *ControlClient) ReportHandoffStop(ctx context.Context, token, id string, report handoff.StopReport) (handoff.Record, error) {
	var out handoff.Record
	err := c.executionRequest(ctx, token, "POST", "/api/hub/handoffs/"+url.PathEscape(id), struct {
		Action string             `json:"action"`
		Report handoff.StopReport `json:"report"`
	}{Action: "stop_report", Report: report}, &out)
	return out, err
}

// UploadHandoffSummary stores one summary body in the Hub CAS and returns the
// digest the later summary_report must name.
func (c *ControlClient) UploadHandoffSummary(ctx context.Context, token, id string, body []byte) (handoff.SummaryDigest, error) {
	var out handoff.SummaryDigest
	err := c.executionRequest(ctx, token, "POST", "/api/hub/handoffs/"+url.PathEscape(id)+"/summary", struct {
		Body string `json:"body"`
	}{Body: string(body)}, &out)
	return out, err
}

// ReportHandoffSummary submits the summary metadata or a fixed summary failure.
func (c *ControlClient) ReportHandoffSummary(ctx context.Context, token, id string, report handoff.SummaryReport) (handoff.Record, error) {
	var out handoff.Record
	err := c.executionRequest(ctx, token, "POST", "/api/hub/handoffs/"+url.PathEscape(id), struct {
		Action string                `json:"action"`
		Report handoff.SummaryReport `json:"report"`
	}{Action: "summary_report", Report: report}, &out)
	return out, err
}

// HandoffSummary downloads the summary body for the target device. The response
// can approach twice the raw summary size once JSON escaping is applied, so it
// uses the summary-specific reader bound instead of the shared 8 MiB one.
func (c *ControlClient) HandoffSummary(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	return c.handoffSummaryContent(ctx, token, id)
}

// handoffSummaryContent mirrors executionRequest's path escaping and status
// mapping but with the summary body bound. It stays a separate read path because
// the shared helper has one fixed decoder limit for every execution response.
func (c *ControlClient) handoffSummaryContent(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	requestPath, err := url.ParseRequestURI("/api/hub/handoffs/" + url.PathEscape(id) + "/summary")
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	endpoint, err := apiURL(c.HubURL, requestPath.Path)
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	endpointURL.RawPath = requestPath.RawPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL.String(), nil)
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := hubHTTP(controlClient).Do(req)
	if err != nil {
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		if ctx.Err() != nil {
			return handoff.SummaryContent{}, ctx.Err()
		}
		return handoff.SummaryContent{}, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return handoff.SummaryContent{}, runner.ErrUnauthorized
	case http.StatusNotFound:
		return handoff.SummaryContent{}, handoff.ErrNotFound
	default:
		return handoff.SummaryContent{}, fmt.Errorf("读取交接摘要失败（HTTP %d）", res.StatusCode)
	}
	var out handoff.SummaryContent
	if err := json.NewDecoder(io.LimitReader(res.Body, maxSummaryResponseBytes)).Decode(&out); err != nil {
		return handoff.SummaryContent{}, err
	}
	return out, nil
}

// ReportHandoffTarget submits the created native session and its first
// history. The Hub binds the copy and marks the handoff ready.
func (c *ControlClient) ReportHandoffTarget(ctx context.Context, token, id string, report handoff.TargetReport) (handoff.Record, error) {
	var out handoff.Record
	err := c.executionRequest(ctx, token, "POST", "/api/hub/handoffs/"+url.PathEscape(id), struct {
		Action string               `json:"action"`
		Report handoff.TargetReport `json:"report"`
	}{Action: "target_report", Report: report}, &out)
	return out, err
}
