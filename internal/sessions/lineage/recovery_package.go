package lineage

import (
	"context"
	"encoding/json"
)

// verifyRecoveryPackage passes an isolated structural view to the verifier.
// Stored labels are claims, not authorization, and a legacy verified claim must
// not short-circuit native/code byte checks. The raw checkpoint used for task
// binding and transaction rechecks is never demoted or changed.
func (s *RecoveryService) verifyRecoveryPackage(ctx context.Context, state State, copy Copy, cp Checkpoint) (RecoveryPackage, error) {
	if s.opts.VerifyPackage == nil {
		return RecoveryPackage{}, ErrUnsupported
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return RecoveryPackage{}, ErrRecoveryInvalid
	}
	var structural State
	if err := json.Unmarshal(raw, &structural); err != nil {
		return RecoveryPackage{}, ErrRecoveryInvalid
	}
	structural.Recoverable = false
	structural.RecoverableCheckpoint = ""
	for id, candidate := range structural.Checkpoints {
		if candidate.Recoverability == "verified" {
			candidate.Recoverability = "partial"
		}
		structural.Checkpoints[id] = candidate
	}
	selected, ok := structural.Checkpoints[cp.ID]
	if !ok {
		return RecoveryPackage{}, ErrMissing
	}
	selected.Recoverability = "partial"
	structural.Checkpoints[cp.ID] = selected
	return s.opts.VerifyPackage(ctx, structural, copy, selected)
}
