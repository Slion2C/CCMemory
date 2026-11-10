package runner

import (
	"context"
	"errors"
	"log"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// ApprovalAdapter is the optional Agent-side bridge for structured approvals.
//
// Core never guesses a permission prompt from terminal output: without an
// adapter, every prompt is answered in the terminal and no structured approval
// exists. An adapter may only report prompts the Agent is genuinely blocked on,
// and may only answer the exact prompt id it reported.
type ApprovalAdapter interface {
	// Pending returns the prompts the Agent is currently waiting for. A prompt
	// that is already answered must not be returned again.
	Pending(ctx context.Context, runID string) ([]sessions.ApprovalRequest, error)
	// Apply delivers one decision. consumed reports that the Agent accepted it;
	// errorCode is a fixed reason when it did not.
	Apply(ctx context.Context, promptID, decision string) (consumed bool, errorCode string, err error)
}

// ApprovalTransport carries prompts and decisions to the Hub.
type ApprovalTransport interface {
	CreateApproval(ctx context.Context, token, sessionKey string, request sessions.ApprovalRequest) (sessions.ApprovalRequest, error)
	ListApprovals(ctx context.Context, token, sessionKey string) ([]sessions.ApprovalRequest, error)
	ConfirmApproval(ctx context.Context, token, sessionKey, id, decision string, consumed bool, errorCode string) (sessions.ApprovalRequest, error)
}

// appliedApproval records one decision already handed to the Agent adapter, so a
// retried confirmation does not replay the action itself.
type appliedApproval struct {
	decision string
	consumed bool
	code     string
}

// syncApprovals publishes new prompts and applies recorded decisions for this
// Runner's active Runs. It is bounded per pass and never blocks a Run: a failed
// approval round only delays a prompt, it does not stop the Agent.
func (p *ProtocolRunner) syncApprovals(ctx context.Context, token string, snap lineage.Snapshot) error {
	if p.Approvals == nil || p.ApprovalAdapter == nil {
		return nil
	}
	var errs []error
	for _, s := range snap.States {
		run := s.Runs[s.CurrentRun]
		if run.ID == "" || run.Runtime != p.runtime {
			continue
		}
		if run.State != "running" && run.State != "initializing" {
			continue
		}
		if err := p.syncRunApprovals(ctx, token, s, run); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *ProtocolRunner) syncRunApprovals(ctx context.Context, token string, s lineage.State, run lineage.Run) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Publish what the Agent is blocked on. The Hub owns identity, so a prompt
	// cannot be moved to another Run by the body.
	pending, err := p.ApprovalAdapter.Pending(ctx, run.ID)
	if err != nil {
		return err
	}
	for i := range pending {
		if i >= sessions.MaxApprovalPerRun {
			break
		}
		request := pending[i]
		request.SessionKey, request.RunID = s.ID, run.ID
		request.DeviceID, request.RuntimeID = p.device, p.runtime.ID
		if request.Revision < 1 {
			request.Revision = 1
		}
		if _, err := p.Approvals.CreateApproval(ctx, token, s.ID, request); err != nil {
			if errors.Is(err, sessions.ErrApprovalConflict) {
				// Already uploaded, or answered while this pass was running.
				continue
			}
			if errors.Is(err, sessions.ErrApprovalInvalid) {
				// A prompt that cannot be represented safely stays in the terminal.
				continue
			}
			return err
		}
	}
	// Apply decisions a phone has already made.
	list, err := p.Approvals.ListApprovals(ctx, token, s.ID)
	if err != nil {
		return err
	}
	for _, request := range list {
		if request.RunID != run.ID || request.State != sessions.ApprovalDecided {
			continue
		}
		// The decision is bound to this exact prompt. Recompute the digest rather
		// than trusting the stored one, so a prompt whose content changed can never
		// be answered by a decision captured for something else.
		digest, err := sessions.ApprovalDigest(request)
		if err != nil || digest != request.Digest {
			log.Printf("审批摘要不匹配，已跳过（%s）", request.ID)
			continue
		}
		// Apply at most once per prompt. A confirmation that failed after the Agent
		// already acted must be retried as a confirmation, not as a second action.
		p.approvalMu.Lock()
		applied, already := p.appliedApprovals[request.ID]
		p.approvalMu.Unlock()
		if already && applied.decision == request.Decision {
			if _, err := p.Approvals.ConfirmApproval(ctx, token, s.ID, request.ID, request.Decision, applied.consumed, applied.code); err != nil {
				if errors.Is(err, sessions.ErrApprovalConflict) {
					continue
				}
				return err
			}
			continue
		}
		consumed, code, applyErr := p.ApprovalAdapter.Apply(ctx, request.ID, request.Decision)
		if applyErr != nil {
			// The Agent may or may not have acted. Record that honestly instead of
			// retrying an action whose effect is unknown.
			code = "provider-error"
			consumed = false
		}
		p.approvalMu.Lock()
		if p.appliedApprovals == nil {
			p.appliedApprovals = map[string]appliedApproval{}
		}
		p.appliedApprovals[request.ID] = appliedApproval{decision: request.Decision, consumed: consumed, code: code}
		p.approvalMu.Unlock()
		if _, err := p.Approvals.ConfirmApproval(ctx, token, s.ID, request.ID, request.Decision, consumed, code); err != nil {
			if errors.Is(err, sessions.ErrApprovalConflict) {
				continue
			}
			return err
		}
		if !consumed {
			log.Printf("审批决定未被 Agent 确认（%s）：%s", request.ID, code)
		}
	}
	return nil
}
