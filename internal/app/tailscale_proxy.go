package app

import (
	"errors"

	"agentrepo/internal/platform/proxysplit"
	"agentrepo/internal/transport/httpapi"
)

// tailscaleProxyAdapter presents the platform capability as the narrow interface
// the HTTP layer owns. Mapping lives here because app is the only package that
// may assemble platform services for transport.
type tailscaleProxyAdapter struct {
	service *proxysplit.Service
}

// newTailscaleProxy binds the Windows platform implementation for Local mode.
func newTailscaleProxy() httpapi.TailscaleProxy {
	return &tailscaleProxyAdapter{
		service: proxysplit.New(proxysplit.Windows(), proxysplit.DefaultOpsRoot()),
	}
}

func (a *tailscaleProxyAdapter) Status() (httpapi.TailscaleProxyStatus, error) {
	snapshot, err := a.service.Describe()
	if err != nil {
		return httpapi.TailscaleProxyStatus{}, err
	}
	status := httpapi.TailscaleProxyStatus{
		SystemProxy: httpapi.TailscaleProxySystemProxy{
			Enabled:      snapshot.SystemProxy.Enabled,
			Server:       snapshot.SystemProxy.Server,
			Bypass:       snapshot.SystemProxy.Bypass,
			OwningClient: snapshot.SystemProxy.OwningClient,
			Conflict:     snapshot.SystemProxy.Conflict,
		},
		Clients: make([]httpapi.TailscaleProxyClient, 0, len(snapshot.Clients)),
	}
	for _, detection := range snapshot.Clients {
		status.Clients = append(status.Clients, httpapi.TailscaleProxyClient{
			Client:              string(detection.Client),
			Name:                detection.Name,
			Version:             detection.Version,
			Running:             detection.Running,
			Mode:                string(detection.Mode),
			Status:              string(detection.Status),
			Reason:              detection.Reason,
			ManualStep:          orEmpty(detection.ManualSteps),
			Present:             orEmpty(detection.Present),
			Pending:             orEmpty(detection.Pending),
			Revision:            detection.Revision,
			RollbackOperationID: detection.RollbackOperationID,
		})
	}
	return status, nil
}

// orEmpty keeps JSON arrays stable so the UI never has to handle null.
func orEmpty(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	return values
}

func (a *tailscaleProxyAdapter) Apply(client, revision string) (httpapi.TailscaleProxyResult, error) {
	outcome, err := a.service.Apply(proxysplit.Client(client), revision)
	if err != nil {
		// The HTTP layer owns its own sentinel so transport never imports the
		// platform package to compare errors.
		if errors.Is(err, proxysplit.ErrStaleRevision) {
			return httpapi.TailscaleProxyResult{}, httpapi.ErrStaleProxyRevision
		}
		return httpapi.TailscaleProxyResult{}, err
	}
	return toProxyResult(outcome), nil
}

func (a *tailscaleProxyAdapter) Rollback(client, operationID string) (httpapi.TailscaleProxyResult, error) {
	outcome, err := a.service.Rollback(proxysplit.Client(client), operationID)
	if err != nil {
		return httpapi.TailscaleProxyResult{}, err
	}
	return toProxyResult(outcome), nil
}

func toProxyResult(outcome proxysplit.Outcome) httpapi.TailscaleProxyResult {
	return httpapi.TailscaleProxyResult{
		State:       outcome.State,
		OperationID: outcome.OperationID,
		Message:     outcome.Message,
		Hints:       outcome.Hints,
	}
}
