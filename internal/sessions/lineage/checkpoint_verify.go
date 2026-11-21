package lineage

import (
	"context"
	"errors"
	"fmt"
)

// Checkpoint verification is expensive and unbounded: it stages up to the CAS
// object ceiling and may spawn several Git child processes (codecheckpoint
// verification imports the bundle into a throwaway repository). Running it
// inside a BEGIN IMMEDIATE transaction held the global SQLite write lock for the
// whole check and turned every other writer into a SQLITE_BUSY timeout.
//
// The write path is therefore split in three:
//
//  1. a read-only snapshot pre-check loads the state and computes the same
//     decision the write would make;
//  2. the verifier runs with no transaction open;
//  3. a short write transaction recomputes the decision, confirms the lease and
//     epoch did not change, then commits the metadata and the CAS pins.
//
// The recomputed decision is authoritative. A verification effect whose exact
// (copy, checkpoint content) pair was not pre-verified is refused instead of
// being executed inside the writer; that only happens when a concurrent write
// changed the target between the two phases, and a retry then sees the stable
// state.
type verifyTarget struct {
	copy       Copy
	checkpoint Checkpoint
}

// checkpointVerificationPlan is the outcome of the outside-transaction phase.
type checkpointVerificationPlan struct {
	epoch   int64
	lease   *Lease
	targets map[string]verifyTarget
}

// gate returns a verifier for the write transaction. A matching pre-verified
// target returns nil; anything else is a conflict, because the write transaction
// must never stage CAS bytes or start Git children while holding the lock.
func (p *checkpointVerificationPlan) gate(base CheckpointVerifier) CheckpointVerifier {
	return func(_ context.Context, c Copy, cp Checkpoint) error {
		if target, ok := p.targets[cp.ID]; ok && target.copy == c && SameCheckpointContent(target.checkpoint, cp) {
			return nil
		}
		return fmt.Errorf("%w: 检查点校验前置条件已变化", ErrConflict)
	}
}

// checkLeaseUnchanged re-checks the fencing facts the pre-flight decision was
// made under. The canonical head is deliberately not compared: the recomputed
// decision owns history/prefix rules, and an advanced head has its own typed
// answer (for example ErrCheckpointLag for a verified checkpoint).
func (p *checkpointVerificationPlan) checkLeaseUnchanged(state State) error {
	if p.epoch != state.Epoch {
		return ErrFenced
	}
	if (p.lease == nil) != (state.Lease == nil) {
		return ErrFenced
	}
	if p.lease != nil {
		if state.Lease.Claim != p.lease.Claim {
			return ErrFenced
		}
		if issued, ok := state.IssuedClaims[p.lease.LeaseID]; !ok || issued != p.lease.Claim {
			return ErrFenced
		}
	}
	return nil
}

// preverifyCheckpoint runs the read-only pre-check and then the verifier outside
// any transaction. It returns nil for actions that have no checkpoint evidence.
func (s *Service) preverifyCheckpoint(ctx context.Context, caller Caller, q Request, hash string) (*checkpointVerificationPlan, error) {
	if q.Action != "checkpoint.put" && q.Action != "checkpoint.audit" {
		return nil, nil
	}
	var plan *checkpointVerificationPlan
	var targets []verifyTarget
	err := s.readTransaction(ctx, func(tx ReadTransaction) error {
		// Mirror the write path's runtime fence and scope checks first, so a
		// request that can never commit does not stage CAS bytes or Git children.
		if caller.DeviceID != q.Runtime.DeviceID && !caller.Admin {
			return ErrForbidden
		}
		if err := currentRuntime(tx, q.Runtime); err != nil {
			return err
		}
		if !validID(q.LineageID) {
			return ErrConflict
		}
		state, err := tx.State(q.LineageID)
		if err != nil {
			return err
		}
		if state.DiscardedBranch() {
			return ErrFenced
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		now := s.now().UTC()
		if err = Expire(tx, &state, now); err != nil {
			return err
		}
		// A durable receipt answers a retry with its first snapshot; no new
		// bytes need proving, so skip verification entirely.
		old, err := tx.Receipt(caller.Principal, q.Action, q.RequestID)
		if err == nil {
			if old.Hash != hash {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		var decision Decision
		var handled bool
		var decisionErr error
		switch q.Action {
		case "checkpoint.put":
			if state.ConnectOnly() {
				return ErrTransportPolicy
			}
			if s.remoteControlPaused(state.ID) {
				return ErrRemoteControl
			}
			bound, err := boundCopy(tx, &state, q)
			if err != nil {
				return err
			}
			decision, handled, decisionErr = DecideCheckpointPut(state, q, bound, func(records int64) (Head, error) {
				return tx.HeadAt(q.LineageID, records)
			}, now)
		case "checkpoint.audit":
			decision, handled, decisionErr = DecideCheckpoint(state, q)
		}
		if decisionErr != nil {
			return decisionErr
		}
		if !handled {
			return nil
		}
		for _, effect := range decision.Effects {
			switch {
			case effect.Audit != nil:
				if s.verify == nil {
					return ErrUnsupported
				}
				cp := effect.Audit.Checkpoint
				c, err := tx.Copy(cp.Claim.CopyID)
				if err != nil {
					return err
				}
				targets = append(targets, verifyTarget{copy: c, checkpoint: cp})
			case effect.Verify != nil:
				if s.verify == nil && effect.Verify.Required {
					return ErrUnsupported
				}
				targets = append(targets, verifyTarget{copy: effect.Verify.Copy, checkpoint: effect.Verify.Checkpoint})
			}
		}
		plan = &checkpointVerificationPlan{epoch: state.Epoch, lease: state.Lease, targets: map[string]verifyTarget{}}
		for _, target := range targets {
			plan.targets[target.checkpoint.ID] = target
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, nil
	}
	// No transaction is open here. A failure keeps the write path's error
	// semantics: the caller sees the verifier's typed error and nothing commits.
	if s.verify != nil {
		for _, target := range targets {
			if err := s.verify(ctx, target.copy, target.checkpoint); err != nil {
				return nil, err
			}
		}
	}
	return plan, nil
}

// withCheckpointVerificationGate returns a shallow Service copy whose verifier
// only accepts the targets already proven outside the write transaction.
func (s *Service) withCheckpointVerificationGate(plan *checkpointVerificationPlan) *Service {
	clone := *s
	clone.verify = plan.gate(s.verify)
	return &clone
}
