package hubclient

import (
	"context"
	"net/url"

	"agentrepo/internal/handoff"
)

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

// HandoffSummary downloads the summary body for the target device.
func (c *ControlClient) HandoffSummary(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	var out handoff.SummaryContent
	err := c.executionRequest(ctx, token, "GET", "/api/hub/handoffs/"+url.PathEscape(id)+"/summary", nil, &out)
	return out, err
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
