package lineage

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Regression for the derived-label bug: accepted evidence decides the read-model label. A stored
// partial claim backed by an accepted target derives "verified" for display and readiness, while
// the immutable checkpoint bytes and the stored claim stay partial. The method must never fall back
// to the claim when evidence exists.
func TestDerivedVerifiedFromPartialClaimWithAcceptedEvidence(t *testing.T) {
	head := Head{Offset: 20, Records: 4, Hash: strings.Repeat("1", 64)}
	cp := testCheckpoint("cp-partial", head)
	cp.Recoverability = "partial"
	stored := cp
	target, copy := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")

	state := State{ID: "x0", HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&state, proofContextFrom(cp, target, copy, "acc-partial"))

	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("accepted evidence did not derive readiness: %+v", state)
	}
	if got := state.EffectiveRecoverability(cp); got != "verified" {
		t.Fatalf("EffectiveRecoverability(partial claim with evidence) = %q, want verified", got)
	}
	if !state.CanRecover(cp) || !state.CanRecoverTarget(cp, target, copy) || !state.CanRecoverRuntime(cp, target) {
		t.Fatal("accepted evidence did not authorize its exact target")
	}
	hint, ok := state.Recovery[cp.ID]
	if !ok || hint.EffectiveRecoverability != "verified" {
		t.Fatalf("derived hint = %+v, present=%v", hint, ok)
	}
	if len(hint.Targets) != 1 || hint.Targets[0].Runtime != target || hint.Targets[0].Copy != copy ||
		len(hint.Targets[0].EvidenceIDs) != 1 || hint.Targets[0].EvidenceIDs[0] != "acc-partial" {
		t.Fatalf("derived target = %+v", hint.Targets)
	}
	if len(hint.EvidenceIDs) != 1 || hint.EvidenceIDs[0] != "acc-partial" {
		t.Fatalf("derived evidence ids = %+v", hint.EvidenceIDs)
	}

	// The immutable claim is untouched by derivation.
	if got := state.Checkpoints[cp.ID]; !reflect.DeepEqual(got, stored) {
		t.Fatalf("derivation mutated the checkpoint:\n got %+v\nwant %+v", got, stored)
	}
	if state.Checkpoints[cp.ID].Recoverability != "partial" || state.Checkpoints[cp.ID].StoredRecoverability != "" {
		t.Fatalf("stored claim was rewritten: %+v", state.Checkpoints[cp.ID])
	}

	// The public hints survive JSON, but the private context does not: a decoded state can plan
	// from the hint and still cannot authorize anything. The method falls back to the stored claim.
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded State
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.CanRecover(cp) || decoded.CanRecoverTarget(cp, target, copy) || decoded.CanRecoverRuntime(cp, target) {
		t.Fatal("JSON round trip reconstructed execution authority")
	}
	if got := decoded.Recovery[cp.ID].EffectiveRecoverability; got != "verified" {
		t.Fatalf("planning hint after JSON = %q, want verified", got)
	}
	if got := decoded.EffectiveRecoverability(decoded.Checkpoints[cp.ID]); got != "partial" {
		t.Fatalf("decoded state without proof derived %q, want fail-closed partial", got)
	}

	// Losing the evidence (for example a revocation) returns the derived label to partial and
	// readiness to false, with the claim still partial.
	ApplyRecoveryProofs(&state, RecoveryProofSet{})
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("empty proof set kept readiness: %+v", state)
	}
	if got := state.EffectiveRecoverability(cp); got != "partial" {
		t.Fatalf("revoked effective label = %q, want partial", got)
	}
	if hint, ok := state.Recovery[cp.ID]; ok && hint.EffectiveRecoverability != "partial" {
		t.Fatalf("revoked hint = %+v", hint)
	}
	if got := state.Checkpoints[cp.ID]; !reflect.DeepEqual(got, stored) {
		t.Fatalf("clearing proofs mutated the checkpoint: %+v", got)
	}
}

// A bare verified claim without accepted evidence still displays partial, and a partial claim
// without evidence stays partial. Neither is readiness.
func TestBareVerifiedClaimWithoutProofStaysPartial(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: strings.Repeat("2", 64)}
	verified := testCheckpoint("cp-verified", head)
	partial := testCheckpoint("cp-partial", head)
	partial.Recoverability = "partial"
	state := State{ID: "x0", HistoryHead: head, Checkpoints: map[string]Checkpoint{verified.ID: verified, partial.ID: partial}}
	ApplyRecoveryProofs(&state, RecoveryProofSet{})
	if state.Recoverable {
		t.Fatal("claims without evidence derived readiness")
	}
	for _, cp := range []Checkpoint{verified, partial} {
		if got := state.EffectiveRecoverability(cp); got != "partial" {
			t.Fatalf("%s effective label = %q, want partial", cp.ID, got)
		}
	}
	if _, ok := state.Recovery[verified.ID]; !ok {
		t.Fatal("unbacked verified claim lost its derived partial hint")
	}
	if _, ok := state.Recovery[partial.ID]; ok {
		t.Fatal("bare partial claim produced a redundant hint")
	}
}
