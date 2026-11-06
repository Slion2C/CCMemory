package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// Existing persisted checkpoints become available without requiring a new save.
func TestIndependentLegacyCheckpointAllowsRecoveryAttemptOnRead(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-verified"] = lineage.Checkpoint{ID: "legacy-verified", Recoverability: "verified", CoversThrough: state.HistoryHead}
		state.Recoverable = true
		state.RecoverableCheckpoint = "legacy-verified"
		return tx.PutState(state)
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := f.svc.Get(ctx, actor(f.a), "x0")
	if err != nil {
		t.Fatal(err)
	}
	if !state.Recoverable || state.RecoverableCheckpoint != "legacy-verified" || state.Checkpoints["legacy-verified"].Recoverability != "verified" {
		t.Fatalf("legacy checkpoint lost restore eligibility: recoverable=%v checkpoint=%q tier=%q", state.Recoverable, state.RecoverableCheckpoint, state.Checkpoints["legacy-verified"].Recoverability)
	}
}
