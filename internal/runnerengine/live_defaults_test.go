package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions/lineage"
)

// productionDefaults returns the fixture with the production live defaults:
// canonical follows its short quiet period and projection is off.
func productionDefaults(f persistFixture) persistFixture {
	f.cfg.CanonicalInterval = livesync.DefaultCanonicalQuiet
	f.cfg.LiveProjection = false
	return f
}

func t0UTC() time.Time { return time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC) }

// With the production defaults a change reaches the Hub as canonical history
// after the five-second quiet period. Nothing is planned, uploaded or stored for
// the opt-in projection channel.
func TestDefaultCanonicalFlushSendsNoProjection(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 4))
	live := f.liveFor(t)
	ctx := context.Background()
	now := t0UTC()
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if head := f.hub.state.HistoryHead; head != lineage.EmptyHead() {
		t.Fatalf("canonical flushed before its quiet period: %+v", head)
	}
	if err := live.syncLease(ctx, now.Add(6*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("default canonical flush: %v", err)
	}
	if head := f.hub.state.HistoryHead; head.Records != 4 {
		t.Fatalf("canonical head after the short quiet period = %+v", head)
	}
	if len(f.hub.livePublishes) != 0 {
		t.Fatalf("a disabled projection channel published %d requests", len(f.hub.livePublishes))
	}
	projection, err := (livesync.ProjectionStore{Dir: live.Dir()}).LoadState(f.hub.state.ID)
	if err != nil || projection.Generation != 0 || projection.Offset != 0 {
		t.Fatalf("a disabled projection channel wrote a cursor: %+v, %v", projection, err)
	}
	status, err := live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Projection.Pending != "none" || status.Projection.HasMore {
		t.Fatalf("a disabled projection channel reported pending work: %+v", status.Projection)
	}
}

// A projection outbox left behind by an older run can never drain while the
// channel is off, so it must not block canonical history forever.
func TestLegacyProjectionOutboxDoesNotBlockCanonicalWhenDisabled(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 3))
	live := f.liveFor(t)
	ps := livesync.ProjectionStore{Dir: live.Dir()}
	if err := os.MkdirAll(live.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	// FenceMode is empty: the legacy exact-head outbox the old barrier was for.
	if err := ps.SavePublish(f.hub.state.ID, lineage.Request{
		Live: &lineage.LivePublish{Kind: lineage.KindProjection, BatchID: "legacy-batch"},
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := t0UTC()
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, now.Add(6*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("legacy projection outbox blocked canonical: %v", err)
	}
	if head := f.hub.state.HistoryHead; head.Records != 3 {
		t.Fatalf("canonical head stayed at %+v behind a disabled projection outbox", head)
	}
}

// A source that never settles must still flush canonical history at MaxWait
// instead of waiting for the five-minute delta ceiling.
func TestCanonicalMaxWaitAdvancesDuringContinuousWrites(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 2))
	live := f.liveFor(t)
	ctx := context.Background()
	start := t0UTC()
	if err := live.syncLease(ctx, start, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	// One append every four seconds: the quiet period never elapses.
	for i := 1; i <= 7; i++ {
		appendRecord(t, f, "continuous write ")
		at := start.Add(time.Duration(4*i) * time.Second)
		if err := live.syncLease(ctx, at, "tok", f.hub.snapshot(), f.hub.state); err != nil {
			t.Fatalf("pass +%ds: %v", 4*i, err)
		}
	}
	// dirtySince is start, and MaxWait is 5x the five-second quiet period.
	if head := f.hub.state.HistoryHead; head.Records < 2 {
		t.Fatalf("canonical MaxWait did not advance history: %+v", head)
	}
	track := live.trackOf(f.hub.state.ID)
	if !track.canon.pending() && !track.canon.dirty.IsZero() {
		t.Fatal("canonical dirty marker lost while changes remain")
	}
}

// A due delta must not move past canonical records that have not reached the Hub
// yet, even when the operator configured a canonical interval slower than delta.
func TestDeltaCannotMovePastUnsentCanonical(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 2))
	f.cfg.CanonicalInterval = 2 * time.Minute
	f.cfg.DeltaInterval = 5 * time.Second
	live := f.liveFor(t)
	ctx := context.Background()
	start := t0UTC()
	if err := live.syncLease(ctx, start, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	appendRecord(t, f, "delta should wait for canonical")
	// 30s is past the delta MaxWait (5x5s) but far below the canonical quiet
	// period, so only the barrier can flush canonical history here.
	err := live.syncLease(ctx, start.Add(30*time.Second), "tok", f.hub.snapshot(), f.hub.state)
	if head := f.hub.state.HistoryHead; head.Records != 3 {
		t.Fatalf("delta moved past unsent canonical records: head=%+v err=%v", head, err)
	}
	// The delta itself still needs a native baseline; forcing canonical first is
	// what this test proves, not that the delta succeeded.
	if !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("expected a baseline-required delta after the forced flush, got %v", err)
	}
}

// A scheduled tick with the production defaults must flush canonical history and
// never invoke the projection flow.
func TestDefaultTickFlushesCanonicalWithoutProjection(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 3))
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	now := t0UTC()
	live.clock = func() time.Time { return now }
	pass := func() {
		live.Offer("tok", f.hub.snapshot())
		live.tick(ctx)
		if err := live.waitPreparations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	now = now.Add(6 * time.Second)
	pass()
	// A scheduled canonical read is prepared on one pass and consumed on a later
	// one, so drain the bounded backlog before judging the result.
	for i := 0; i < 16 && f.hub.state.HistoryHead.Records != 3; i++ {
		now = now.Add(time.Second)
		pass()
	}
	if head := f.hub.state.HistoryHead; head.Records != 3 {
		t.Fatalf("default tick did not flush canonical: %+v", head)
	}
	for _, q := range f.hub.livePublishes {
		if q.Live != nil && q.Live.Kind == lineage.KindProjection {
			t.Fatal("default tick published projection while the channel is off")
		}
	}
}

// The engine resolves an unset canonical interval, and it never lets a faster
// delta interval run ahead of canonical history.
func TestCanonicalIntervalFollowsFasterDeltaWhenUnset(t *testing.T) {
	converged := newPersistFixture(t, 2)
	converged.cfg.CanonicalInterval = 0
	converged.cfg.DeltaInterval = 2 * time.Second
	live := converged.liveFor(t)
	if live.canonDB.Quiet != 2*time.Second {
		t.Fatalf("unset canonical interval with a faster delta = %s, want 2s", live.canonDB.Quiet)
	}
	explicitFixture := newPersistFixture(t, 2)
	explicitFixture.cfg.CanonicalInterval = 30 * time.Second
	explicitFixture.cfg.DeltaInterval = 2 * time.Second
	explicit := explicitFixture.liveFor(t)
	if explicit.canonDB.Quiet != 30*time.Second {
		t.Fatalf("an explicit canonical interval must win over a faster delta: %s", explicit.canonDB.Quiet)
	}
}

// The delta channel becomes ready at its own 60-second quiet period. By then the
// canonical tail is already on the Hub, so readiness must not flush canonical
// again or read the transcript.
func TestDeltaReadyAtSixtySecondsWithoutExtraCanonicalRead(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 3))
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	start := t0UTC()
	captureBaselineFor(t, ctx, live, f, start)
	appendRecord(t, f, "delta ready at sixty seconds")
	now := start.Add(4 * time.Minute)
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, now.Add(6*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("canonical flush: %v", err)
	}
	head := f.hub.state.HistoryHead
	publishes, batches := len(f.hub.livePublishes), len(f.hub.batchIDs)
	if ledger := mustLedger(t, live, f); ledger.Baseline.CheckpointID == "" {
		t.Fatal("the fixture must have a committed baseline before testing delta readiness")
	}
	reads := live.transcriptReads.Load()
	for _, at := range []time.Duration{12 * time.Second, 30 * time.Second, 55 * time.Second} {
		if err := live.syncLease(ctx, now.Add(at), "tok", f.hub.snapshot(), f.hub.state); err != nil {
			t.Fatalf("quiet wait +%s: %v", at, err)
		}
	}
	if got := live.transcriptReads.Load(); got != reads {
		t.Fatalf("waiting for the delta quiet period read the transcript %d times", got-reads)
	}
	if len(f.hub.livePublishes) != publishes {
		t.Fatal("delta published before its 60-second quiet period")
	}
	if err := live.syncLease(ctx, now.Add(61*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("delta ready at 60s: %v", err)
	}
	if len(f.hub.livePublishes) <= publishes {
		t.Fatal("delta was not ready at its 60-second quiet period")
	}
	if len(f.hub.batchIDs) != batches {
		t.Fatal("delta readiness re-triggered a canonical upload")
	}
	if got := live.transcriptReads.Load(); got != reads {
		t.Fatalf("delta readiness triggered %d extra canonical transcript reads", got-reads)
	}
	if f.hub.state.HistoryHead != head {
		t.Fatalf("canonical head moved during delta readiness: %+v -> %+v", head, f.hub.state.HistoryHead)
	}
}

// After the five-second canonical flush, a source without a delta baseline has
// nothing left to do. Idle passes must not read the transcript again or create a
// baseline implicitly.
func TestCanonicalFlushWithoutBaselineStaysIdleWithoutReads(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 3))
	live := f.liveFor(t)
	ctx := context.Background()
	start := t0UTC()
	if err := live.syncLease(ctx, start, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, start.Add(6*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	head := f.hub.state.HistoryHead
	if head.Records != 3 {
		t.Fatalf("canonical tail did not flush: %+v", head)
	}
	status, err := live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Delta.Pending != "baseline-required" || len(f.hub.checkpoints) != 0 {
		t.Fatalf("unexpected baseline state: %+v / checkpoints=%d", status.Delta, len(f.hub.checkpoints))
	}
	reads, publishes, checkpoints := live.transcriptReads.Load(), len(f.hub.livePublishes), len(f.hub.checkpoints)
	for _, at := range []time.Duration{12 * time.Second, 18 * time.Second, 30 * time.Second} {
		if err := live.syncLease(ctx, start.Add(at), "tok", f.hub.snapshot(), f.hub.state); err != nil {
			t.Fatalf("idle pass +%s: %v", at, err)
		}
	}
	if got := live.transcriptReads.Load(); got != reads {
		t.Fatalf("idle passes re-read the transcript %d times", got-reads)
	}
	if len(f.hub.livePublishes) != publishes || len(f.hub.checkpoints) != checkpoints {
		t.Fatal("idle passes published or captured work")
	}
	if f.hub.state.HistoryHead != head {
		t.Fatalf("idle passes moved canonical history: %+v -> %+v", head, f.hub.state.HistoryHead)
	}
	// The disabled projection row stays idle and carries no stale state.
	if status.Projection.Pending != "none" || status.Projection.Error != "" || status.Projection.HasMore {
		t.Fatalf("disabled projection row is not idle: %+v", status.Projection)
	}
}

// A projection error left in status-*.json by an earlier run must disappear once
// the channel is off; reporting it forever would describe work this Runner will
// never do.
func TestDisabledProjectionDropsStaleDiagnosticError(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 2))
	live := f.liveFor(t)
	ctx := context.Background()
	start := t0UTC()
	stale := liveStatus{Version: 1, Lineage: f.hub.state.ID,
		Projection: liveChannelStatus{Pending: "unacknowledged", Error: "budget_capacity", HasMore: true, SourceOffset: 1},
		Delta:      liveChannelStatus{Pending: "baseline-required"},
	}
	raw, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(live.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live.statusPath(f.hub.state.ID), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, start, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	status, err := live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Projection.Pending != "none" || status.Projection.Error != "" || status.Projection.HasMore || status.Projection.LastAck != nil {
		t.Fatalf("stale projection state survived the disabled channel: %+v", status.Projection)
	}
	if status.Delta.Pending != "baseline-required" {
		t.Fatalf("delta row was disturbed: %+v", status.Delta)
	}
}

// A canonical failure blocks delta planning, so it may surface on the delta row
// while unsent canonical bodies remain. It is canonical's error: recovering
// canonical must clear it even though the delta has not reached an ACK.
func TestCanonicalFailureClearsItsDeltaDiagnosticOnRecovery(t *testing.T) {
	f := productionDefaults(newPersistFixture(t, 3))
	live := f.liveFor(t)
	ctx := context.Background()
	start := t0UTC()
	if err := live.syncLease(ctx, start, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	f.hub.batchErr = errors.New("hub refused the canonical batch")
	if err := live.syncLease(ctx, start.Add(6*time.Second), "tok", f.hub.snapshot(), f.hub.state); err == nil {
		t.Fatal("the rejected canonical flush must fail the pass")
	}
	status, err := live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Canonical.Error == "" {
		t.Fatal("canonical failure is missing from the canonical row")
	}
	if status.Delta.Error != status.Canonical.Error {
		t.Fatalf("blocking canonical failure is not visible on the delta row: %+v", status.Delta)
	}
	f.hub.batchErr = nil
	if err := live.syncLease(ctx, start.Add(12*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("canonical recovery: %v", err)
	}
	status, err = live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Canonical.Error != "" {
		t.Fatalf("canonical row kept the stale error: %+v", status.Canonical)
	}
	if status.Delta.Error != "" {
		t.Fatalf("a canonical-owned delta error survived canonical recovery: %+v", status.Delta)
	}
	if status.Delta.Pending != "baseline-required" {
		t.Fatalf("delta row lost its real pending state: %+v", status.Delta)
	}
}
