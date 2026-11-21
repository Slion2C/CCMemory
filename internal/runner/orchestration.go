package runner

import (
	"agentrepo/internal/sessions"
	"context"
)

// Orchestrate advances application preparation/import steps. It cannot issue
// managed leases or assert stop evidence; those are primitive protocol calls.
func (x *Executor) Orchestrate(ctx context.Context, token string, p *ProtocolRunner) error {
	runtime := p.runtime
	all, err := x.Transport.Executions(ctx, token)
	if err != nil {
		return err
	}
	for _, e := range all {
		t := e.Transfer
		if t == nil || x.PrepareTransfer == nil {
			continue
		}
		actor := t.Target
		if t.Phase == "source" {
			actor = t.Source
		}
		if actor.DeviceID != runtime.DeviceID || actor.RuntimeID != runtime.ID {
			continue
		}
		if t.Phase != "source" && t.Phase != "target" && t.Phase != "importing" {
			continue
		}
		report, prepErr := x.PrepareTransfer(ctx, token, e)
		report.Attempt, report.Phase = t.Attempt, t.Phase
		if prepErr != nil {
			report.Error = prepErr.Error()
		}
		if prepErr == nil && t.Phase == "importing" {
			if err = p.Step(ctx, token); err != nil {
				return err
			}
		}
		if _, err = x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "transfer_report", Claim: actor.Claim(e.Key), Report: &report}); err != nil {
			return err
		}
	}
	return nil
}

// MaintainManaged serves the existing terminal/input UI from the canonical Run.
func (x *Executor) MaintainManaged(ctx context.Context, token string, r ProtocolReceipt, process ManagedProcess) error {
	claim := sessions.RunClaim{SessionKey: r.LineageID, RunID: r.Run.ID, DeviceID: r.Run.Runtime.DeviceID, RuntimeID: r.Run.Runtime.ID, OwnerVersion: r.Run.Epoch}
	if x.Stream != nil && x.streams[r.Run.ID] == nil {
		streamCtx, cancel := context.WithCancel(context.Background())
		x.streams[r.Run.ID] = cancel
		x.streamWG.Add(1)
		go func() { defer x.streamWG.Done(); _ = x.Stream(streamCtx, token, claim, process) }()
	}
	all, err := x.Transport.Executions(ctx, token)
	if err != nil {
		return err
	}
	for _, e := range all {
		if e.Key != r.LineageID || x.DeliverInput == nil || (e.Transfer != nil && e.Transfer.Phase != "complete") {
			continue
		}
		for _, input := range e.Inputs {
			if input.State == "delivered" {
				continue
			}
			q := sessions.ExecutionRequest{Action: "reserve_input", Claim: claim, InputID: input.ID}
			if _, err = x.Transport.UpdateExecution(ctx, token, e.Key, q); err != nil {
				return err
			}
			if err = x.DeliverInput(ctx, process, input.ID, input.Text); err != nil {
				return err
			}
			q.Action = "ack_input"
			if _, err = x.Transport.UpdateExecution(ctx, token, e.Key, q); err != nil {
				return err
			}
		}
	}
	return nil
}
