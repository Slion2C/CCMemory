package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"agentrepo/internal/sessions/lineage"
)

func TestNewCheckpointIDHasIndependentSnapshotEntropy(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		id, err := NewCheckpointID()
		if err != nil || len(id) != 75 || !strings.HasPrefix(id, "checkpoint-") || seen[id] {
			t.Fatalf("invalid or repeated snapshot identity: %q, %v", id, err)
		}
		seen[id] = true
	}
	id, err := newCheckpointIDFrom(bytes.NewReader(bytes.Repeat([]byte{0x5a}, 32)))
	if err != nil || id != "checkpoint-"+strings.Repeat("5a", 32) {
		t.Fatalf("identity must bind all 32 entropy bytes: %s, %v", id, err)
	}
}

func TestNewCheckpointIDEntropyFailureFailsClosed(t *testing.T) {
	if id, err := newCheckpointIDFrom(bytes.NewReader(make([]byte, 31))); id != "" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short entropy must not yield an identity: %q, %v", id, err)
	}
	failure := errors.New("entropy unavailable")
	if id, err := newCheckpointIDFrom(iotest.ErrReader(failure)); id != "" || !errors.Is(err, failure) {
		t.Fatalf("failed entropy must not yield an identity: %q, %v", id, err)
	}
}

type checkpointConfirmTransport struct {
	snapshot    lineage.Snapshot
	snapshotErr error
	reads       int
}

func (tr *checkpointConfirmTransport) ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error) {
	return lineage.Result{}, errors.New("unexpected action")
}
func (tr *checkpointConfirmTransport) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	tr.reads++
	return tr.snapshot, tr.snapshotErr
}
func (tr *checkpointConfirmTransport) ProtocolHistory(context.Context, string, string, int64) (lineage.HistoryPage, error) {
	return lineage.HistoryPage{}, errors.New("unexpected history read")
}

func TestCheckpointReceiptRequiresExactStoredSnapshot(t *testing.T) {
	candidate := lineage.Checkpoint{ID: "legacy-checkpoint", Manifest: "original-manifest", Recoverability: "partial", CaptureMode: "live", Objects: []string{"a", "b"},
		Claim: lineage.Claim{CopyID: "copy", LeaseID: "lease", Epoch: 1}}
	for _, name := range []string{"matching", "wrong-manifest", "wrong-native-cut", "missing-code", "missing-id", "wrong-lineage", "missing-state-match", "missing-state-mismatch", "archived-denied", "archived-allowed", "unsafe-legacy-demotion"} {
		t.Run(name, func(t *testing.T) {
			want := candidate
			stored := candidate
			allowArchived := false
			wantOK := false
			state := lineage.State{ID: "lineage", Checkpoints: map[string]lineage.Checkpoint{candidate.ID: stored}}
			result := lineage.Result{State: &state}
			switch name {
			case "matching":
				stored.Objects = []string{"b", "a", "a"}
				wantOK = true
			case "wrong-manifest", "missing-state-mismatch":
				stored.Manifest = "other-manifest"
			case "wrong-native-cut":
				stored.NativeCut.Offset++
			case "missing-code":
				want.Code = &lineage.CodeBinding{CheckpointID: candidate.ID, TreeSHA: "new-code"}
			case "missing-id":
				delete(state.Checkpoints, candidate.ID)
			case "wrong-lineage":
				state.ID = "other-lineage"
			case "missing-state-match":
				wantOK = true
			case "archived-denied":
				stored.Archived = true
			case "archived-allowed":
				stored.Archived, allowArchived, wantOK = true, true, true
			case "unsafe-legacy-demotion":
				want.Recoverability = "verified"
				stored.Recoverability, stored.StoredRecoverability = "partial", "verified"
			}
			if name != "missing-id" {
				state.Checkpoints[candidate.ID] = stored
			}
			tr := &checkpointConfirmTransport{snapshot: lineage.Snapshot{States: []lineage.State{state}}}
			if strings.HasPrefix(name, "missing-state-") {
				result.State = nil
			}
			p := &ProtocolRunner{Transport: tr, token: "synthetic"}
			actual, err := p.confirmCheckpoint(context.Background(), "lineage", want, result, allowArchived)
			if wantOK {
				if err != nil || !lineage.SameCheckpointContent(actual, stored) || actual.Archived != stored.Archived {
					t.Fatalf("matching stored snapshot was not confirmed: %+v, %v", actual, err)
				}
			} else if !errors.Is(err, lineage.ErrCheckpointReceipt) {
				t.Fatalf("mismatched stored snapshot must fail closed: %+v, %v", actual, err)
			}
			if (result.State == nil && tr.reads != 1) || (result.State != nil && tr.reads != 0) {
				t.Fatalf("snapshot fallback must occur only for missing State, reads=%d", tr.reads)
			}
		})
	}
}
