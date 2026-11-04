package hubclient

import (
	"context"
	"net/url"

	"agentrepo/internal/sessions/lineage"
)

// ListeningInventory reports discovered native sessions. The Hub returns the
// explicit selection; discovery alone never imports history.
func (c *ControlClient) ListeningInventory(ctx context.Context, token string, in []lineage.Listening, rt lineage.Runtime) (lineage.Inventory, error) {
	var out lineage.Inventory
	err := c.executionRequest(ctx, token, "POST", "/api/hub/candidates", struct {
		Runtime    lineage.Runtime     `json:"runtime"`
		Candidates []lineage.Listening `json:"candidates"`
	}{rt, in}, &out)
	return out, err
}

func (c *ControlClient) ListeningSelection(ctx context.Context, token, device string) (lineage.Inventory, error) {
	var out lineage.Inventory
	err := c.executionRequest(ctx, token, "GET", "/api/hub/candidates?deviceId="+url.QueryEscape(device), nil, &out)
	return out, err
}
