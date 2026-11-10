package runnerengine

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func TestLegacyExactHeadOutboxFinishesWithoutRewriting(t *testing.T) {
	f := newPersistFixture(t, 600)
	worker := f.liveFor(t)
	worker.store = newRecordingStore()
	now := schedT0
	worker.clock = func() time.Time { return now }
	ctx := context.Background()
	for tick := 0; tick < 24; tick++ {
		worker.Offer("tok", f.hub.snapshot())
		worker.tick(ctx)
		// A scheduled pass only admits its CPU read. Wait for admitted work, and the
		// next pass consumes it.
		if err := worker.waitPreparations(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(10 * time.Minute)
	}
	if f.hub.state.HistoryHead.Records != 600 {
		t.Fatal("legacy barrier never released canonical")
	}
	accepted := false
	for _, r := range f.hub.liveReceipts {
		accepted = accepted || r.Kind == lineage.KindProjection
	}
	if !accepted {
		t.Fatal("legacy exact-head projection never completed")
	}
	for _, q := range f.hub.livePublishes {
		if q.Live.FenceMode != "" {
			t.Fatal("old Hub received an unadvertised fence mode")
		}
	}
}

func TestNewLiveRequestOptsInOnlyAfterAdvertisement(t *testing.T) {
	f := newPersistFixture(t, 1)
	worker := f.liveFor(t)
	old := worker.liveRequest(f.hub.state, f.copy, lineage.KindProjection, "batch", nil, true, "")
	if old.Live.FenceMode != "" {
		t.Fatal("unadvertised opt-in")
	}
	snap := f.hub.snapshot()
	snap.Capabilities = []string{lineage.CapabilityLivePrefixFence}
	worker.learnLiveCapabilities(snap)
	fresh := worker.liveRequest(f.hub.state, f.copy, lineage.KindProjection, "newbatch", nil, true, "")
	if fresh.Live.FenceMode != lineage.LiveFenceModePrefix {
		t.Fatal("advertised capability not used for new request")
	}
	if old.Live.FenceMode != "" {
		t.Fatal("existing request mutated")
	}
	worker.learnLiveCapabilities(f.hub.snapshot())
	if q := worker.liveRequest(f.hub.state, f.copy, lineage.KindProjection, "later", nil, true, ""); q.Live.FenceMode != "" {
		t.Fatal("capability downgrade ignored")
	}
}
