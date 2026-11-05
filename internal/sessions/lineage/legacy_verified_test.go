package lineage

import (
	"errors"
	"testing"
)

// A verified label stored before the production verifier refused it is still in the Hub's
// state. Without trusted native resume evidence it must not authorize recovery, whatever Code
// it carries. A partial checkpoint at the same head stays on record but authorizes nothing.
func TestLegacyVerifiedWithoutProofDoesNotAuthorizeRecovery(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{ID: "ckpt-legacy", Recoverability: "verified", CoversThrough: head,
		Code: &CodeBinding{CheckpointID: "ckpt-legacy"}}
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	refreshRecoverable(&state)
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("a legacy verified label without proof authorized recovery: %+v", state)
	}
	if err := covered(&state, cp.ID); !errors.Is(err, ErrCheckpointLag) {
		t.Fatalf("covered must refuse a legacy verified label without proof: %v", err)
	}
	partial := Checkpoint{ID: "ckpt-partial", Recoverability: "partial", CoversThrough: head}
	state.Checkpoints[partial.ID] = partial
	refreshRecoverable(&state)
	if state.Recoverable {
		t.Fatal("a partial checkpoint must not authorize recovery")
	}
}
