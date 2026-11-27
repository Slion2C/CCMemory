package app

import (
	"context"
	"errors"
	"sort"

	"agentrepo/internal/handoff"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
)

// handoffRedactor adapts the shared redaction rules to the handoffhub port.
// Keeping the concrete package in app lets handoffhub depend on handoff and
// injected ports only.
type handoffRedactor struct{}

func (handoffRedactor) Text(value string) string { return redact.Text(value) }

func (handoffRedactor) RuleVersion() string { return redact.RuleVersion }

// handoffSource resolves a Hub lineage as a handoff source. It adapts the
// lineage protocol to the handoff package's consumer-side port, so the
// administrator service never imports transport or storage.
type handoffSource struct {
	protocol *lineage.Service
}

func (h handoffSource) HandoffSource(ctx context.Context, caller handoff.Caller, lineageID string) (handoff.Source, error) {
	if h.protocol == nil {
		return handoff.Source{}, handoff.ErrSourceNotBound
	}
	view, err := h.protocol.Session(ctx, lineage.Caller{
		Principal: caller.Principal,
		DeviceID:  caller.DeviceID,
		Admin:     caller.Admin,
		Repos:     caller.Repos,
	}, lineageID)
	if err != nil {
		// A hidden branch and a missing or foreign lineage are the same
		// rejection: the source is not an administrator-visible Hub session.
		if errors.Is(err, lineage.ErrMissing) || errors.Is(err, lineage.ErrForbidden) {
			return handoff.Source{}, handoff.ErrSourceNotBound
		}
		return handoff.Source{}, err
	}
	agent := view.Agent
	if agent == "" {
		agent = view.State.Agent
	}
	deviceID := handoffSourceDevice(view)
	sourceCWD := view.State.DeviceWorkspaces[deviceID]
	if sourceCWD == "" && view.Workspace != nil && view.Workspace.DeviceID == deviceID {
		sourceCWD = view.Workspace.CWD
	}
	if sourceCWD == "" && view.Workspace != nil {
		sourceCWD = view.Workspace.CWD
	}
	return handoff.Source{
		LineageID:   view.ID,
		Title:       view.Title,
		Agent:       agent,
		DeviceID:    deviceID,
		CWD:         sourceCWD,
		CopyID:      view.State.DeviceCopies[deviceID],
		ConnectOnly: view.State.ConnectOnly(),
	}, nil
}

// handoffSourceDevice picks the device that owns the current run. Falling back
// to bound copies keeps a never-started lineage usable. An empty value is
// allowed at creation: the source may not have run yet.
func handoffSourceDevice(view lineage.SessionView) string {
	if view.State.CurrentRun != "" {
		if run, ok := view.State.Runs[view.State.CurrentRun]; ok && run.Runtime.DeviceID != "" {
			return run.Runtime.DeviceID
		}
	}
	if view.State.Lease != nil && view.State.Lease.Runtime.DeviceID != "" {
		return view.State.Lease.Runtime.DeviceID
	}
	devices := make([]string, 0, len(view.State.DeviceCopies)+len(view.Copies))
	for device := range view.State.DeviceCopies {
		devices = append(devices, device)
	}
	if len(devices) == 0 {
		for _, copy := range view.Copies {
			devices = append(devices, copy.DeviceID)
		}
	}
	if len(devices) == 0 {
		return ""
	}
	sort.Strings(devices)
	return devices[0]
}
