package lineage

import "testing"

// The Hub derives "recoverable" from the exact canonical head. A checkpoint that
// covers more records than the current head does not prove the head is reachable,
// so it must never outrank the checkpoint that matches the head exactly.
func TestIndependentRecoverableRequiresExactHead(t *testing.T) {
	// SYNTHETIC premise: the verified label is treated as proven here, only to test head and evidence selection.
	defer SetRecoveryProofForTest(func(Checkpoint) bool { return true })()
	head := Head{Offset: 500, Records: 5, Hash: "5f0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	ahead := Head{Offset: 900, Records: 9, Hash: "aa0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	state := State{
		HistoryHead: head,
		Checkpoints: map[string]Checkpoint{
			"cp-exact": {ID: "cp-exact", Recoverability: "verified", CoversThrough: head},
			"cp-ahead": {ID: "cp-ahead", Recoverability: "verified", CoversThrough: ahead},
		},
	}
	refreshRecoverable(&state)
	if !state.Recoverable || state.RecoverableCheckpoint != "cp-exact" {
		t.Fatalf("recoverable=%v checkpoint=%q, want true/cp-exact: only cp-exact covers the current head",
			state.Recoverable, state.RecoverableCheckpoint)
	}
}

// Two verified checkpoints can carry the same record count with different chain
// hashes. The tie must be broken by the head, not by identifier ordering, or the
// answer depends on which one sorts first.
func TestIndependentRecoverableIgnoresIdentifierOrder(t *testing.T) {
	// SYNTHETIC premise: the verified label is treated as proven here, only to test head and evidence selection.
	defer SetRecoveryProofForTest(func(Checkpoint) bool { return true })()
	head := Head{Offset: 500, Records: 5, Hash: "5f0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	other := Head{Offset: 500, Records: 5, Hash: "bb0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	state := State{
		HistoryHead: head,
		Checkpoints: map[string]Checkpoint{
			// The exact match sorts last, so identifier order alone picks the wrong one.
			"cp-aaa-other": {ID: "cp-aaa-other", Recoverability: "verified", CoversThrough: other},
			"cp-zzz-exact": {ID: "cp-zzz-exact", Recoverability: "verified", CoversThrough: head},
		},
	}
	refreshRecoverable(&state)
	if !state.Recoverable || state.RecoverableCheckpoint != "cp-zzz-exact" {
		t.Fatalf("recoverable=%v checkpoint=%q, want true/cp-zzz-exact", state.Recoverable, state.RecoverableCheckpoint)
	}
}

// When nothing covers the current head, the lineage is not recoverable and no
// checkpoint may be advertised as the recoverable one.
func TestIndependentRecoverableDoesNotNameStaleCheckpoint(t *testing.T) {
	head := Head{Offset: 500, Records: 5, Hash: "5f0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	stale := Head{Offset: 400, Records: 4, Hash: "cc0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	state := State{
		HistoryHead: head,
		Checkpoints: map[string]Checkpoint{
			"cp-stale": {ID: "cp-stale", Recoverability: "verified", CoversThrough: stale},
		},
	}
	refreshRecoverable(&state)
	if state.Recoverable {
		t.Fatalf("stale checkpoint must not make the lineage recoverable")
	}
	if state.RecoverableCheckpoint != "" {
		t.Fatalf("checkpoint=%q, want empty: a stale checkpoint is not the recoverable one", state.RecoverableCheckpoint)
	}
}
