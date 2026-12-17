package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"agentrepo/internal/live"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

func TestBaselineReceiptRequiresAuthoritativeMatchingSnapshot(t *testing.T) {
	requested := lineage.Checkpoint{
		ID: "checkpoint-receipt", Manifest: strings.Repeat("a", 64), Objects: []string{strings.Repeat("b", 64)},
		NativeCut:     lineage.NativeCut{Offset: 10, Records: 1, Hash: strings.Repeat("c", 64), AdapterVersion: "test"},
		CoversThrough: lineage.EmptyHead(), Recoverability: "partial", CaptureMode: "live",
		Claim: lineage.Claim{LeaseID: "lease", Epoch: 1, CopyID: "copy", Runtime: lineage.Runtime{DeviceID: "device", ID: "runtime", Generation: 1}},
	}
	for _, kind := range []string{"exact", "missing-state-fallback", "missing-checkpoint", "wrong-lineage", "wrong-manifest", "wrong-cut", "wrong-code", "archived", "missing-state-and-snapshot"} {
		t.Run(kind, func(t *testing.T) {
			actual := requested
			state := lineage.State{ID: "lineage", Checkpoints: map[string]lineage.Checkpoint{requested.ID: actual}}
			result := lineage.Result{State: &state}
			snapshot := lineage.Snapshot{States: []lineage.State{state}}
			switch kind {
			case "missing-state-fallback":
				result.State = nil
			case "missing-checkpoint":
				state.Checkpoints = nil
			case "wrong-lineage":
				state.ID = "other-lineage"
			case "wrong-manifest":
				actual.Manifest = strings.Repeat("d", 64)
				state.Checkpoints[requested.ID] = actual
			case "wrong-cut":
				actual.NativeCut.Offset++
				state.Checkpoints[requested.ID] = actual
			case "wrong-code":
				actual.Code = &lineage.CodeBinding{}
				state.Checkpoints[requested.ID] = actual
			case "archived":
				actual.Archived = true
				state.Checkpoints[requested.ID] = actual
			case "missing-state-and-snapshot":
				result.State = nil
				snapshot.States = nil
			}
			live := &LiveSync{snapshots: fakeSnapshots{snap: snapshot}}
			got, err := live.confirmedBaselineCheckpoint(context.Background(), "token", "lineage", requested, result)
			if kind == "exact" || kind == "missing-state-fallback" {
				if err != nil || !lineage.SameCheckpointContent(got, requested) {
					t.Fatalf("matching stored checkpoint not confirmed: %+v, %v", got, err)
				}
			} else if !errors.Is(err, lineage.ErrCheckpointReceipt) {
				t.Fatalf("%s accepted an unconfirmed package: %+v, %v", kind, got, err)
			}
		})
	}
}

type checkpointAckTransport struct {
	runner.ProtocolTransport
	change func(lineage.Result) lineage.Result
}

func (t checkpointAckTransport) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	result, err := t.ProtocolTransport.ProtocolAction(ctx, token, q)
	if err == nil && q.Action == "checkpoint.put" {
		result = t.change(result)
	}
	return result, err
}

func TestCaptureBaselineDoesNotWriteLedgerForMismatchedACK(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
	live.protocol.Transport = checkpointAckTransport{ProtocolTransport: f.hub, change: func(result lineage.Result) lineage.Result {
		// The actual liveHub stored a package, but the purported success response
		// points to different content under the same ID. Do not invent a ledger.
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var changed lineage.Result
		if err := json.Unmarshal(raw, &changed); err != nil {
			t.Fatal(err)
		}
		for id, cp := range changed.State.Checkpoints {
			cp.Manifest = strings.Repeat("e", 64)
			changed.State.Checkpoints[id] = cp
		}
		return changed
	}}
	err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	if !errors.Is(err, lineage.ErrCheckpointReceipt) {
		t.Fatalf("mismatching checkpoint ACK must fail closed: %v", err)
	}
	if _, ok, err := (livesync.LedgerStore{Dir: live.dir}).Load(f.hub.state.ID); err != nil || ok {
		t.Fatalf("candidate not confirmed by ACK became the baseline: ok=%v err=%v", ok, err)
	}
}

func TestCaptureBaselinePreservesDistinctCaptureIdentityAtSameHead(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
	capture := live.protocol.Capture
	ids := []string{"checkpoint-capture-owned-one", "checkpoint-capture-owned-two"}
	calls := 0
	live.protocol.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		cp, err := capture(ctx, r, mode)
		if err == nil {
			cp.ID = ids[calls]
			if cp.Code != nil {
				// The code binding is part of the checkpoint identity.
				cp.Code.CheckpointID = cp.ID
			}
			calls++
		}
		return cp, err
	}
	for _, id := range ids {
		if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
			t.Fatal(err)
		}
		if got := mustLedger(t, live, f).Baseline.CheckpointID; got != id {
			t.Fatalf("capture identity was replaced by a history-head ID: got %s want %s", got, id)
		}
	}
	if len(f.hub.state.Checkpoints) != 2 || f.hub.state.Checkpoints[ids[0]].CoversThrough != f.hub.state.Checkpoints[ids[1]].CoversThrough {
		t.Fatal("different captures at the same canonical head must remain separate snapshots")
	}
}

func TestCaptureBaselineAcceptsExactSnapshotFallback(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
	live.protocol.Transport = checkpointAckTransport{ProtocolTransport: f.hub, change: func(result lineage.Result) lineage.Result {
		result.State = nil // The explicit snapshot must confirm the stored content.
		return result
	}}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatal(err)
	}
	ledger := mustLedger(t, live, f)
	actual, ok := f.hub.state.Checkpoints[ledger.Baseline.CheckpointID]
	if !ok || ledger.Baseline.ManifestSHA256 != actual.Manifest || ledger.Offset != actual.NativeCut.Offset {
		t.Fatalf("ledger must name the actual stored package: ledger=%+v actual=%+v", ledger, actual)
	}
}
