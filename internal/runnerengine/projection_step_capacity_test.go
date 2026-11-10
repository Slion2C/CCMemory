package runnerengine

import (
	"context"
	"encoding/json"
	"testing"

	"agentrepo/internal/runner/livesync"
)

func TestScheduledProjectionFitsPacketsRatherThanWholeCycle(t *testing.T) {
	f := newPersistFixture(t, 1)
	worker := f.liveFor(t)
	worker.store = newRecordingStore()
	ctx := context.Background()
	state := livesync.ProjectionState{SourceKey: f.hub.state.ID}
	batch, err := worker.planProjection(ctx, worker.adapters[f.item.Agent], f.item, state, mustSize(t, f.file))
	if err != nil {
		t.Fatal(err)
	}
	batch, q, err := worker.fitProjectionRequest(ctx, worker.store, f.hub.state, f.copy, f.item, state, batch, mustSize(t, f.file))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	worker.budgetMax = int64(len(wire))
	worker.sched.active = true
	defer func() { worker.sched.active = false }()
	stepped := worker.objectStore("tok", f.copy, f.rt.DeviceID, f.item.RepoKey, f.hub.state.ID)
	fit, request, err := worker.fitProjectionRequest(ctx, stepped, f.hub.state, f.copy, f.item, state, batch, mustSize(t, f.file))
	if err != nil {
		t.Fatalf("legal per-request capacity refused: %v", err)
	}
	if len(fit.Records) != 1 || fit.Records[0].Omitted {
		t.Fatal("a legal body was omitted only to fit an obsolete aggregate reservation")
	}
	manifest, err := fit.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cost, _, err := projectionReservationCost(stepped, request, manifest)
	if err != nil || cost > worker.budgetMax {
		t.Fatalf("largest packet cost %d: %v", cost, err)
	}
	whole, _, err := projectionReservationCost(worker.store, request, manifest)
	if err != nil || whole <= worker.budgetMax {
		t.Fatal("fixture did not require multiple windows for the whole cycle")
	}
}
