package runnerengine

import (
	"context"
	"testing"
	"time"
)

// Once a change has been sent and the source is unchanged, later ticks must not send
// again. The first tick after a send may re-plan and find nothing. Every tick after
// that must be idle, with no new batches, live publishes or uploaded objects.
func TestIdleTicksDoNotResendUnchangedSource(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	store := newRecordingStore()
	live.store = store
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)

	appendRecord(t, f, "one change to send once")
	now := t0.Add(4 * time.Minute)
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("send tick: %v", err)
	}
	if len(f.hub.livePublishes) == 0 {
		t.Fatal("the change must be sent before the idle window, or the idle check proves nothing")
	}
	// The tick right after the send may re-plan once.
	if err := live.syncLease(ctx, now.Add(4*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("settle tick: %v", err)
	}
	sends := func() (int, int, int) {
		return len(f.hub.batchIDs), len(f.hub.livePublishes), len(store.objects)
	}
	b0, p0, o0 := sends()
	r0 := live.transcriptReads.Load()
	for i := 6; i <= 12; i += 2 {
		if err := live.syncLease(ctx, now.Add(time.Duration(i)*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
			t.Fatalf("idle tick +%dm: %v", i, err)
		}
	}
	b1, p1, o1 := sends()
	if b1 != b0 || p1 != p0 || o1 != o0 {
		t.Fatalf("idle ticks sent again: batches %d->%d publishes %d->%d objects %d->%d", b0, b1, p0, p1, o0, o1)
	}
	// The stronger check: an idle tick must not start a transcript read at all. Sending
	// nothing is not enough, because the old defect re-entered the pass and re-read.
	if r1 := live.transcriptReads.Load(); r1 != r0 {
		t.Fatalf("idle ticks read the transcript %d times", r1-r0)
	}
}
