package lineage

import (
	"testing"
)

// Existing checkpoints become eligible for an attempted restore without a native probe.
func TestLegacyCheckpointsAllowRecoveryAttemptWithoutProof(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{ID: "ckpt-legacy", Recoverability: "verified", CoversThrough: head,
		Code: &CodeBinding{CheckpointID: "ckpt-legacy"}}
	state := State{HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	refreshRecoverable(&state)
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("legacy checkpoint unavailable for an attempt: %+v", state)
	}
	if err := CheckRecoveryCheckpoint(&state, cp.ID); err != nil {
		t.Fatal(err)
	}
	partial := Checkpoint{ID: "ckpt-partial", Recoverability: "partial", CoversThrough: head}
	state.Checkpoints[partial.ID] = partial
	refreshRecoverable(&state)
	if !RecoveryAuthorized(partial) {
		t.Fatal("partial checkpoint unavailable for an attempt")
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
			err := CheckRecoveryCheckpoint(&state, tc.id)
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
