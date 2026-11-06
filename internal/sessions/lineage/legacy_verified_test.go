package lineage

import (
	"errors"
	"testing"
)

// A verified label stored before the production verifier refused it is still in the Hub's
// state. Without accepted evidence it must not authorize recovery, whatever code it carries. The
// derived display shows partial, but the stored checkpoint is never rewritten.
func TestLegacyVerifiedWithoutProofDoesNotAuthorizeRecovery(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := testCheckpoint("ckpt-legacy", head)
	cp.Recoverability = "verified"
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&state, RecoveryProofSet{})
	refreshRecoverable(&state)
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("a legacy verified label without evidence authorized recovery: %+v", state)
	}
	a, ca := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	if err := coveredForTarget(&state, cp.ID, a, ca); !errors.Is(err, ErrCheckpointLag) {
		t.Fatalf("execution gate accepted a legacy verified label without evidence: %v", err)
	}

	// Accepted evidence for the exact target permits the execution gate. The same proof never
	// authorizes another copy.
	proved := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&proved, proofContextFrom(cp, a, ca, "acc-1"))
	if err := coveredForTarget(&proved, cp.ID, a, ca); err != nil {
		t.Fatalf("exact target was refused: %v", err)
	}
	other := ca
	other.ID = "copy-other"
	if err := coveredForTarget(&proved, cp.ID, a, other); !errors.Is(err, ErrCheckpointLag) {
		t.Fatalf("another copy was authorized: %v", err)
	}

	// A partial checkpoint without evidence stays on record and authorizes nothing either.
	partial := Checkpoint{ID: "ckpt-partial", Recoverability: "partial", CoversThrough: head}
	state.Checkpoints[partial.ID] = partial
	refreshRecoverable(&state)
	if state.Recoverable {
		t.Fatal("a partial checkpoint must not authorize recovery")
	}
}
