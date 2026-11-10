package runnerengine

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Exercise tick, not the unlimited compatibility syncLease path. Canonical
// batches must chain across rounds while missing delta baseline stays local to
// delta and does not prevent the independent history-only projection.
func TestLiveTickDrainsCanonicalAndProjectsWithoutBaseline(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 600)
	f.hub.livePrefix = true
	live := f.liveFor(t)
	live.store = newRecordingStore()
	now := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	live.clock = func() time.Time { return now }
	// pass runs one scheduled tick, then waits for the CPU reads it admitted. The
	// next pass consumes each completed read, so the wait keeps the test deterministic.
	pass := func() {
		live.Offer("tok", f.hub.snapshot())
		live.tick(ctx)
		if err := live.waitPreparations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	now = now.Add(10 * time.Minute)
	pass()
	// Each 256-record window needs one admitting pass and one consuming pass. The
	// 600-record backlog therefore spans several passes, and the bound allows for more.
	for i := 0; i < 32 && (f.hub.state.HistoryHead.Records != 600 || len(f.hub.livePublishes) == 0); i++ {
		now = now.Add(time.Second)
		pass()
	}
	if f.hub.state.HistoryHead.Records != 600 {
		t.Fatalf("canonical backlog did not drain: %+v", f.hub.state.HistoryHead)
	}
	projected := false
	for _, q := range f.hub.livePublishes {
		if q.Live != nil && q.Live.Kind == lineage.KindProjection {
			projected = true
		}
		if q.Live != nil && q.Live.Kind == lineage.KindDelta {
			t.Fatal("delta without a native baseline was published")
		}
	}
	if !projected {
		t.Fatal("delta baseline failure prevented projection")
	}
	status, err := live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Delta.Error != ErrNeedBaseline.Error() {
		t.Fatalf("missing delta baseline not diagnosed: %+v", status.Delta)
	}
	if status.Projection.Error != "" {
		t.Fatalf("delta failure leaked into projection: %+v", status.Projection)
	}
}
