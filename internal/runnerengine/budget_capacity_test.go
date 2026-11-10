package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/runner/livesync"
)

func TestProjectionCapacityChangeKeepsPendingPublishImmutable(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	f.hub.loseLiveAcks = 1
	if err := os.MkdirAll(live.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	send := func() error {
		return live.sendProjection(ctx, live.store, "tok", f.hub.state, f.copy, f.item, mustSize(t, f.file))
	}
	if err := send(); err == nil {
		t.Fatal("fixture must leave an already published projection without its ACK")
	}
	live.budgetMax = 1
	ps := livesync.ProjectionStore{Dir: live.dir}
	_, path, ok, err := ps.LoadPending(f.hub.state.ID)
	if err != nil || !ok {
		t.Fatalf("projection task missing: %v", err)
	}
	manifestBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	q, saved, err := ps.LoadPublish(f.hub.state.ID)
	if err != nil || !saved {
		t.Fatalf("publish missing: %v", err)
	}
	wireBefore, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	if err := send(); !errors.Is(err, livesync.ErrBudgetRequestTooLarge) || refused(err) {
		t.Fatalf("capacity does not become sufficient just by retrying: %v", err)
	}
	manifestAfter, err := os.ReadFile(path)
	if err != nil || string(manifestBefore) != string(manifestAfter) || len(f.hub.livePublishes) != 1 {
		t.Fatalf("refused projection was changed or sent: %v", err)
	}
	live.budgetMax = 1 << 30
	if err := send(); err != nil {
		t.Fatalf("capacity increase should replay the saved projection: %v", err)
	}
	if len(f.hub.livePublishes) != 2 {
		t.Fatalf("want one initial publish and one identical replay, got %d", len(f.hub.livePublishes))
	}
	wireAfter, _ := json.Marshal(f.hub.livePublishes[1])
	if string(wireBefore) != string(wireAfter) {
		t.Fatal("capacity recovery changed the persisted projection request")
	}
	state, err := ps.LoadState(f.hub.state.ID)
	if err != nil || state.Offset != mustSize(t, f.file) {
		t.Fatalf("projection ACK did not commit: %+v %v", state, err)
	}
}

func TestDeltaCapacityChangeKeepsPendingPublishImmutable(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(filepath.Join(live.dir, "deltas"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	manualCheckpoint(t, ctx, live, f)
	if ok, err := live.adoptCheckpoint(ctx, f.hub.state, f.copy, f.item); err != nil || !ok {
		t.Fatalf("initial baseline adoption = %v, %v", ok, err)
	}
	before := mustLedger(t, live, f).Offset
	appendRecord(t, f, "delta whose publish receipt is lost")
	// Leave a real immutable task at manifest-uploaded: the liveHub applies the
	// batch and the response is lost.
	f.hub.loseLiveAcks = 1
	if err := live.sendDelta(ctx, "tok", live.store, f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("a lost live receipt must fail the first publish")
	}
	ts := livesync.TaskStore{Dir: filepath.Join(live.dir, "deltas")}
	tasks, err := ts.Load()
	if err != nil || len(tasks) != 1 || tasks[0].State != livesync.StateManifestUploaded {
		t.Fatalf("want one manifest-uploaded task: %v %+v", err, tasks)
	}
	wireBefore, _ := json.Marshal(tasks[0].Publish)
	manifestBefore, err := os.ReadFile(tasks[0].ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	// Now shrink the configured capacity below the persisted publish size.
	live.budgetMax = 1
	store := live.objectStore("tok", f.copy, f.rt.DeviceID, f.item.RepoKey, f.hub.state.ID)
	err = live.replayDeltas(ctx, store, "tok", f.hub.state, f.file)
	if !errors.Is(err, livesync.ErrBudgetRequestTooLarge) || refused(err) {
		t.Fatalf("capacity retry must stay pending and fail closed: %v", err)
	}
	if got := mustLedger(t, live, f).Offset; got != before {
		t.Fatalf("unacknowledged delta moved cursor: %d -> %d", before, got)
	}
	reloaded, err := ts.Load()
	if err != nil || len(reloaded) != 1 {
		t.Fatalf("capacity refusal deleted the task: %v %d", err, len(reloaded))
	}
	manifestAfter, err := os.ReadFile(reloaded[0].ManifestPath)
	if err != nil || string(manifestBefore) != string(manifestAfter) {
		t.Fatalf("capacity refusal changed or dropped the delta manifest: %v", err)
	}
	wireAfterRefusal, _ := json.Marshal(reloaded[0].Publish)
	if string(wireBefore) != string(wireAfterRefusal) {
		t.Fatal("capacity refusal rewrote the persisted delta request")
	}
	live.budgetMax = 1 << 30
	if err := live.replayDeltas(ctx, store, "tok", f.hub.state, f.file); err != nil {
		t.Fatalf("capacity increase should replay the saved delta: %v", err)
	}
	wireAfter, _ := json.Marshal(reloaded[0].Publish)
	if string(wireBefore) != string(wireAfter) {
		t.Fatal("capacity recovery changed the persisted delta request")
	}
	if got := mustLedger(t, live, f).Offset; got != mustSize(t, f.file) {
		t.Fatalf("delta ACK did not commit: %d", got)
	}
	if pending, _ := ts.Load(); len(pending) != 0 {
		t.Fatalf("acknowledged delta stayed pending: %d", len(pending))
	}
}
