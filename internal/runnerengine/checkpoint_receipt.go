package runnerengine

import (
	"context"

	"agentrepo/internal/sessions/lineage"
)

// confirmedBaselineCheckpoint returns Hub facts, never a merely submitted
// candidate. An HTTP success or matching checkpoint ID alone cannot authorize
// a local ledger to reference a manifest the Hub did not actually store.
func (l *LiveSync) confirmedBaselineCheckpoint(ctx context.Context, token, lineageID string, requested lineage.Checkpoint, result lineage.Result) (lineage.Checkpoint, error) {
	if lineageID == "" || requested.ID == "" {
		return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
	}
	state := result.State
	if state == nil {
		if l.snapshots == nil {
			return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
		}
		snapshot, err := l.snapshots.ProtocolSnapshot(ctx, token)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		for i := range snapshot.States {
			if snapshot.States[i].ID == lineageID {
				state = &snapshot.States[i]
				break
			}
		}
	}
	if state == nil || state.ID != lineageID {
		return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
	}
	actual, ok := state.Checkpoints[requested.ID]
	if !ok || actual.Archived || !lineage.SameCheckpointContent(actual, requested) {
		return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
	}
	return actual, nil
}
