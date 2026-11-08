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
