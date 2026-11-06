package lineage

import "testing"

// The Hub derives "recoverable" from the exact canonical head. A checkpoint that covers more
// records than the current head does not prove the head is reachable, so it must never outrank the
// checkpoint that matches the head exactly. Only an explicit proof context grants readiness.
func TestIndependentRecoverableRequiresExactHead(t *testing.T) {
	head := Head{Offset: 500, Records: 5, Hash: "5f0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	ahead := Head{Offset: 900, Records: 9, Hash: "aa0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	exact := testCheckpoint("cp-exact", head)
	future := testCheckpoint("cp-ahead", ahead)
	state := State{
		HistoryHead: head,
		Checkpoints: map[string]Checkpoint{exact.ID: exact, future.ID: future},
	}
	a, ca := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	ApplyRecoveryProofs(&state, RecoveryProofSet{entries: []recoveryProof{
		proofContextFor(exact, a, ca, "acc-exact"),
		proofContextFor(future, a, ca, "acc-ahead"),
	}})
	if !state.Recoverable || state.RecoverableCheckpoint != "cp-exact" {
		t.Fatalf("recoverable=%v checkpoint=%q, want true/cp-exact: only cp-exact covers the current head",
			state.Recoverable, state.RecoverableCheckpoint)
	}
}

// Two checkpoints can carry the same record count with different chain hashes. The tie is broken by
// the exact head, never by identifier ordering alone.
func TestIndependentRecoverableIgnoresIdentifierOrder(t *testing.T) {
	head := Head{Offset: 500, Records: 5, Hash: "5f0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	other := Head{Offset: 500, Records: 5, Hash: "bb0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	exact := testCheckpoint("cp-zzz-exact", head)
	miss := testCheckpoint("cp-aaa-other", other)
	state := State{
		HistoryHead: head,
		Checkpoints: map[string]Checkpoint{exact.ID: exact, miss.ID: miss},
	}
	a, ca := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	ApplyRecoveryProofs(&state, RecoveryProofSet{entries: []recoveryProof{
		proofContextFor(exact, a, ca, "acc-exact"),
		proofContextFor(miss, a, ca, "acc-other"),
	}})
	if !state.Recoverable || state.RecoverableCheckpoint != "cp-zzz-exact" {
		t.Fatalf("recoverable=%v checkpoint=%q, want true/cp-zzz-exact", state.Recoverable, state.RecoverableCheckpoint)
	}
}

// When nothing covers the current head, the lineage is not recoverable and no checkpoint may be
// advertised as the recoverable one, even when accepted evidence backs the stale checkpoint.
func TestIndependentRecoverableDoesNotNameStaleCheckpoint(t *testing.T) {
	head := Head{Offset: 500, Records: 5, Hash: "5f0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	stale := Head{Offset: 400, Records: 4, Hash: "cc0d1c2b3a4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b0a1f2e3d4c5b6a7f8e9d0c"}
	cp := testCheckpoint("cp-stale", stale)
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	a, ca := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	ApplyRecoveryProofs(&state, proofContextFrom(cp, a, ca, "acc-stale"))
	if state.Recoverable {
		t.Fatalf("stale checkpoint must not make the lineage recoverable")
	}
	if state.RecoverableCheckpoint != "" {
		t.Fatalf("checkpoint=%q, want empty: a stale checkpoint is not the recoverable one", state.RecoverableCheckpoint)
	}
}
