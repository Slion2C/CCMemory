package lineage

import "testing"

// Reading legacy checkpoints preserves their evidence labels and permits a restore attempt.
func TestNormalizeLegacyStateKeepsStoredEvidenceAndAllowsAttempt(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{ID: "ckpt-n", Recoverability: "verified", CoversThrough: head, Manifest: "m",
		Objects: []string{"o1"}, Code: &CodeBinding{CheckpointID: "ckpt-n", ManifestSHA256: "cm", BundleSHA256: "cb"}}
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}, Recoverable: true, RecoverableCheckpoint: cp.ID}
	NormalizeLegacyState(&state)
	got := state.Checkpoints[cp.ID]
	if got.Recoverability != "verified" || got.StoredRecoverability != "" {
		t.Fatalf("label = %q stored %q; want original verified label", got.Recoverability, got.StoredRecoverability)
	}
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("derived recovery fields were not rederived: %+v", state)
	}
	if got.Manifest != "m" || len(got.Objects) != 1 || got.Code == nil || got.Code.BundleSHA256 != "cb" {
		t.Fatalf("code or native evidence was altered: %+v", got)
	}
}

// Previously demoted packages also become eligible through the normal read path.
func TestNormalizeLegacyStateAllowsPreviouslyDemotedCheckpoint(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{ID: "ckpt-p", Recoverability: "partial", CoversThrough: head, Code: &CodeBinding{CheckpointID: "ckpt-p"}}
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	NormalizeLegacyState(&state)
	got := state.Checkpoints[cp.ID]
	if got.Recoverability != "partial" || got.StoredRecoverability != "" {
		t.Fatalf("a stored checkpoint must not be demoted: %+v", got)
	}
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("a proved exact head must stay recoverable: %+v", state)
	}
}
