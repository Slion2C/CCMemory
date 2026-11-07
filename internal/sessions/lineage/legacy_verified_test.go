package lineage

import "testing"

// A verified label stored before the production verifier refused it is still in the Hub's state.
// It permits a restore attempt, which execution re-verifies. It never becomes displayed proof:
// Recoverable and RecoverableCheckpoint stay empty without accepted evidence, and the stored
// checkpoint is never rewritten.
func TestLegacyVerifiedLabelAllowsAttemptButNotProof(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := testCheckpoint("ckpt-legacy", head)
	cp.Recoverability = "verified"
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&state, RecoveryProofSet{})
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("a legacy verified label without evidence was displayed as proven: %+v", state)
	}
	if !state.Restorable || state.RestorableCheckpoint != cp.ID {
		t.Fatalf("legacy checkpoint unavailable for an attempt: %+v", state)
	}
	if err := CheckRestoreCheckpoint(&state, cp.ID); err != nil {
		t.Fatal(err)
	}
	if got := state.EffectiveRecoverability(cp); got == "verified" {
		t.Fatalf("effective label = %q without evidence", got)
	}

	// Accepted evidence for the exact target backs proof. The same proof never backs another copy.
	a, ca := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	proved := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&proved, proofContextFrom(cp, a, ca, "acc-1"))
	if !proved.CanRecoverTarget(cp, a, ca) {
		t.Fatal("exact target was refused proof")
	}
	other := ca
	other.ID = "copy-other"
	if proved.CanRecoverTarget(cp, a, other) {
		t.Fatal("another copy was authorized by proof")
	}

	// A partial checkpoint without evidence stays on record and is available for an attempt.
	partial := Checkpoint{ID: "ckpt-partial", Recoverability: "partial", CoversThrough: head}
	state.Checkpoints[partial.ID] = partial
	NormalizeLegacyState(&state)
	if !CanAttemptRestore(partial) {
		t.Fatal("partial checkpoint unavailable for an attempt")
	}
	if err := CheckRestoreCheckpoint(&state, partial.ID); err != nil {
		t.Fatalf("partial exact checkpoint refused an attempt: %v", err)
	}
}

func TestCheckpointCoverageDistinguishesMissingProofFromHistoryLag(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "head"}
	for _, tc := range []struct {
		name string
		cp   Checkpoint
		id   string
		want string
	}{
		{"partial exact", Checkpoint{ID: "cp", Recoverability: "partial", CoversThrough: head}, "cp", ""},
		{"unnamed partial exact", Checkpoint{ID: "cp", Recoverability: "partial", CoversThrough: head}, "", ""},
		{"behind", Checkpoint{ID: "cp", Recoverability: "partial", CoversThrough: EmptyHead()}, "cp", "checkpoint_lag"},
		{"archived", Checkpoint{ID: "cp", Recoverability: "partial", CoversThrough: head, Archived: true}, "cp", "checkpoint_lag"},
		{"missing", Checkpoint{}, "", "checkpoint_lag"},
		{"different hash", Checkpoint{ID: "cp", Recoverability: "partial", CoversThrough: Head{Offset: 10, Records: 2, Hash: "other"}}, "cp", "checkpoint_lag"},
		{"explicit missing", Checkpoint{ID: "cp", Recoverability: "partial", CoversThrough: head}, "another", "checkpoint_lag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{tc.cp.ID: tc.cp}}
			NormalizeLegacyState(&state)
			err := CheckRestoreCheckpoint(&state, tc.id)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("coverage error = %v, want %s", err, tc.want)
			}
		})
	}
}
