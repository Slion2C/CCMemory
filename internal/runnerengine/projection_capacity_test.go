package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/runner/livesync"
)

func TestProjectionCapacityPlanningSplitsStampedRequests(t *testing.T) {
	f := newPersistFixture(t, 8)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	// Include long escaped metadata, not only message bytes, in the request cap.
	f.copy.HomeID = strings.Repeat("escaped-\"\\目录", 25)
	live.budgetMax = 7000
	ctx := context.Background()
	state := livesync.ProjectionState{SourceKey: f.hub.state.ID}
	size := mustSize(t, f.file)
	batches := 0
	for state.Offset < size {
		batch, err := live.planProjection(ctx, live.adapters[f.item.Agent], f.item, state, size)
		if err != nil {
			t.Fatal(err)
		}
		batch, q, err := live.fitProjectionRequest(ctx, live.store, f.hub.state, f.copy, f.item, state, batch, size)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := batch.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		cost, wireSize, err := projectionReservationCost(live.store, q, manifest)
		if err != nil || cost > live.budgetMax || wireSize > maxLiveRequestBytes {
			t.Fatalf("stamped request exceeded capacity: cost=%d wire=%d err=%v", cost, wireSize, err)
		}
		if state.Offset == 0 && len(batch.Records) >= 8 {
			t.Fatal("fixture must split its initial candidate")
		}
		if batch.End.Offset <= state.Offset || batch.Identity == "" || len(batch.PrefixSHA256) != 64 {
			t.Fatalf("fitting lost source proof or progress: %+v", batch)
		}
		prefix, _, err := livesync.PrefixDigest(ctx, f.file, batch.End.Offset, checkpointengine.MaxPrefixVerifyBytes)
		if err != nil || prefix != batch.PrefixSHA256 {
			t.Fatalf("sizing placeholder escaped instead of the selected native cut: %v", err)
		}
		state, err = livesync.ApplyAck(state, batch)
		if err != nil {
			t.Fatal(err)
		}
		batches++
		if batches > 8 {
			t.Fatal("planning did not make bounded record progress")
		}
	}
	if batches < 2 || state.Records != 8 {
		t.Fatalf("want complete nonduplicated coverage, batches=%d records=%d", batches, state.Records)
	}
}

func TestProjectionCapacityPlanningOmitsSingleLongTextBeforeUpload(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	store := newRecordingStore()
	live.store = store
	live.budgetMax = 5000
	if err := os.MkdirAll(live.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(claudeLine(t, f.item.CWD, "user", strings.Repeat("large text ", 2000)) + "\n")
	if err := os.WriteFile(f.file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := live.sendProjection(ctx, store, "tok", f.hub.state, f.copy, f.item, int64(len(raw))); err != nil {
		t.Fatal(err)
	}
	if len(store.objects) != 1 || len(f.hub.livePublishes) != 1 {
		t.Fatal("oversized candidates must not be uploaded before fitting")
	}
	q := f.hub.livePublishes[0]
	var batch livesync.ProjectionBatch
	if err := json.Unmarshal(q.Live.Manifest, &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Records) != 1 || !batch.Records[0].Omitted || len(batch.Records[0].Messages) != 0 || batch.End.Offset != int64(len(raw)) || batch.Canonical || batch.Recoverable {
		t.Fatalf("single-record omission lost the history-only boundary: %+v", batch)
	}
	if source, err := os.ReadFile(f.file); err != nil || string(source) != string(raw) {
		t.Fatal("projection fitting changed native bytes")
	}
}

func TestProjectionPlanningCountsRealBlobInitAndComplete(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	ctx := context.Background()
	state := livesync.ProjectionState{SourceKey: f.hub.state.ID}
	batch, err := live.planProjection(ctx, live.adapters[f.item.Agent], f.item, state, mustSize(t, f.file))
	if err != nil {
		t.Fatal(err)
	}
	// No network is used by planning. Long escaped metadata is nevertheless
	// counted using the same init serializer as the real BlobClient.
	store := live.objectStore("tok", f.copy, f.rt.DeviceID, strings.Repeat("quoted-\"中文", 100), f.hub.state.ID)
	batch, q, err := live.fitProjectionRequest(ctx, store, f.hub.state, f.copy, f.item, state, batch, mustSize(t, f.file))
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := batch.Marshal()
	realCost, _, err := projectionReservationCost(store, q, manifest)
	if err != nil {
		t.Fatal(err)
	}
	withoutInit, _, err := projectionReservationCost(newRecordingStore(), q, manifest)
	if err != nil || realCost <= withoutInit+2 {
		t.Fatalf("real Blob init/complete overhead was omitted: real=%d unmetered=%d err=%v", realCost, withoutInit, err)
	}
	live.budgetMax = withoutInit
	if _, _, err := live.fitProjectionRequest(ctx, store, f.hub.state, f.copy, f.item, state, batch, mustSize(t, f.file)); !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
		t.Fatalf("capacity that ignores mandatory Blob metadata must fail before sending: %v", err)
	}
}

func TestProjectionImpossibleCapacityDoesNotPersistNewWork(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	store := newRecordingStore()
	live.store = store
	live.budgetMax = 1
	if err := os.MkdirAll(live.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	err := live.sendProjection(context.Background(), store, "tok", f.hub.state, f.copy, f.item, mustSize(t, f.file))
	if !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
		t.Fatalf("capacity below the minimum envelope must be explicit: %v", err)
	}
	ps := livesync.ProjectionStore{Dir: live.dir}
	if _, _, pending, err := ps.LoadPending(f.hub.state.ID); err != nil || pending {
		t.Fatalf("new work must not become an immutable oversized task: pending=%v err=%v", pending, err)
	}
	if len(store.objects) != 0 || len(f.hub.livePublishes) != 0 {
		t.Fatal("impossible new work reached the wire")
	}
}
