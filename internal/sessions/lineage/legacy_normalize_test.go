package lineage

import "testing"

// NormalizeLegacyState demotes an unproved verified label, keeps the original as provenance,
// and leaves code, manifests and objects alone.
func TestNormalizeLegacyStateDemotesUnprovedVerifiedKeepsEvidence(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{ID: "ckpt-n", Recoverability: "verified", CoversThrough: head, Manifest: "m",
		Objects: []string{"o1"}, Code: &CodeBinding{CheckpointID: "ckpt-n", ManifestSHA256: "cm", BundleSHA256: "cb"}}
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}, Recoverable: true, RecoverableCheckpoint: cp.ID}
	NormalizeLegacyState(&state)
	got := state.Checkpoints[cp.ID]
	if got.Recoverability != "partial" || got.StoredRecoverability != "verified" {
		t.Fatalf("label = %q stored %q; want partial with verified provenance", got.Recoverability, got.StoredRecoverability)
	}
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("derived recovery fields were not rederived: %+v", state)
	}
	if got.Manifest != "m" || len(got.Objects) != 1 || got.Code == nil || got.Code.BundleSHA256 != "cb" {
		t.Fatalf("code or native evidence was altered: %+v", got)
	}
}

// Under a synthetic proof the verified label is kept, so the test-only premise still works
// through the normal read path.
func TestNormalizeLegacyStateKeepsProvedVerifiedUnderSyntheticProof(t *testing.T) {
	defer SetRecoveryProofForTest(func(Checkpoint) bool { return true })()
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{ID: "ckpt-p", Recoverability: "verified", CoversThrough: head, Code: &CodeBinding{CheckpointID: "ckpt-p"}}
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	NormalizeLegacyState(&state)
	got := state.Checkpoints[cp.ID]
	if got.Recoverability != "verified" || got.StoredRecoverability != "" {
		t.Fatalf("a proved checkpoint must not be demoted: %+v", got)
	}
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("a proved exact head must stay recoverable: %+v", state)
	}
}
