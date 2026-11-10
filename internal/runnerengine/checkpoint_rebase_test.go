package runnerengine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// A saved baseline is not permanent: an explicit manual checkpoint must be able
// to replace it after a native rewrite, without opting into automatic capture.
func TestManualCheckpointRebasesExistingLiveLedgerWithoutBootstrap(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(filepath.Join(live.dir, "deltas"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	original := manualCheckpoint(t, ctx, live, f)
	adopted, err := live.adoptCheckpoint(ctx, f.hub.state, f.copy, f.item)
	if err != nil || !adopted {
		t.Fatalf("initial checkpoint adoption = %v, %v", adopted, err)
	}

	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), "message 0", "revised 0", 1))
	if err := os.WriteFile(f.file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := live.sendDelta(ctx, "tok", live.store, f.hub.state, f.copy, f.item); !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("rewritten source needs an explicit baseline, got %v", err)
	}
	if got := mustLedger(t, live, f).Baseline.CheckpointID; got != original.ID {
		t.Fatalf("failed adoption changed the old ledger to %s", got)
	}

	replacement := manualCheckpoint(t, ctx, live, f)
	if replacement.ID == original.ID {
		t.Fatal("rewrite must produce a different checkpoint")
	}
	appendRecord(t, f, "tail following the replacement checkpoint")
	if err := live.sendDelta(ctx, "tok", live.store, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("manual checkpoint must unblock the existing ledger: %v", err)
	}
	ledger := mustLedger(t, live, f)
	if ledger.Baseline.CheckpointID != replacement.ID || ledger.Offset != mustSize(t, f.file) || ledger.LivePublished != replacement.ID {
		t.Fatalf("replacement ledger = %+v", ledger)
	}
	last := f.hub.livePublishes[len(f.hub.livePublishes)-1].Live
	if last.Kind != lineage.KindDelta || !last.Rebase || last.BaselineCheckpointID != replacement.ID {
		t.Fatalf("replacement delta must rebase: %+v", last)
	}
}

// Exercise the scheduler, not just sendDelta: native-only metadata can be
// rewritten while canonical history stays identical. A later manual checkpoint
// must recover delta delivery on the next due pass without recapturing a bundle.
func TestManualCheckpointRepairsDeltaThroughSyncLease(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(filepath.Join(live.dir, "deltas"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	manualCheckpoint(t, ctx, live, f)
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	pass := func(at time.Time) error {
		return live.syncLease(ctx, at, "tok", f.hub.snapshot(), f.hub.state)
	}
	if err := pass(now); err != nil {
		t.Fatal(err)
	}
	if err := pass(now.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), `"version":"2.1.316"`, `"version":"2.1.316","nativeRevision":1`))
	if err := os.WriteFile(f.file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	appendRecord(t, f, "turn before the new manual checkpoint")
	replacement := manualCheckpoint(t, ctx, live, f)
	appendRecord(t, f, "turn after the new manual checkpoint")
	if err := pass(now.Add(4 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := pass(now.Add(6 * time.Minute)); err != nil {
		t.Fatalf("manual checkpoint should recover the scheduled delta: %v", err)
	}
	if got := mustLedger(t, live, f); got.Baseline.CheckpointID != replacement.ID || got.Offset != mustSize(t, f.file) {
		t.Fatalf("scheduled repair ledger = %+v", got)
	}
}

// Truncation can make the newest usable checkpoint smaller than the old one.
// Selection must validate candidates, not assume that the largest cut is current.
func TestManualCheckpointRebasesTruncatedLiveLedger(t *testing.T) {
	f := newPersistFixture(t, 6)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(filepath.Join(live.dir, "deltas"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	original := manualCheckpoint(t, ctx, live, f)
	if ok, err := live.adoptCheckpoint(ctx, f.hub.state, f.copy, f.item); err != nil || !ok {
		t.Fatalf("initial checkpoint adoption = %v, %v", ok, err)
	}
	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.SplitAfter(string(raw), "\n")[0]
	if err := os.WriteFile(f.file, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	replacement := manualCheckpoint(t, ctx, live, f)
	if replacement.NativeCut.Offset >= original.NativeCut.Offset {
		t.Fatal("fixture must create a shorter checkpoint")
	}
	appendRecord(t, f, "tail after truncation")
	if err := live.sendDelta(ctx, "tok", live.store, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("shorter explicit checkpoint must repair the ledger: %v", err)
	}
	if got := mustLedger(t, live, f); got.Baseline.CheckpointID != replacement.ID || got.Offset != mustSize(t, f.file) {
		t.Fatalf("shorter replacement ledger = %+v", got)
	}
}

// A small baseline's head sample must stop at its original cut. Appending bytes
// up to and beyond 512 must not force a new full capture on every turn.
func TestSmallLiveBaselineAppendsWithoutRecapture(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(filepath.Join(live.dir, "deltas"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cp := manualCheckpoint(t, ctx, live, f)
	if cp.NativeCut.Offset >= 512 {
		t.Fatal("fixture must start below the head sample size")
	}
	if ok, err := live.adoptCheckpoint(ctx, f.hub.state, f.copy, f.item); err != nil || !ok {
		t.Fatalf("initial checkpoint adoption = %v, %v", ok, err)
	}
	for i := 0; i < 4; i++ {
		appendRecord(t, f, "another appended turn")
		if err := live.sendDelta(ctx, "tok", live.store, f.hub.state, f.copy, f.item); err != nil {
			t.Fatalf("append %d must extend the same small baseline: %v", i, err)
		}
		if got := mustLedger(t, live, f); got.Baseline.CheckpointID != cp.ID || got.Offset != mustSize(t, f.file) {
			t.Fatalf("append %d ledger = %+v", i, got)
		}
	}
}

// A checkpoint that belongs to another physical copy is never a repair for a
// saved ledger, even if its native prefix matches the rewritten source.
func TestExistingLedgerDoesNotRebaseToAnotherCopyCheckpoint(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(filepath.Join(live.dir, "deltas"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	original := manualCheckpoint(t, ctx, live, f)
	if ok, err := live.adoptCheckpoint(ctx, f.hub.state, f.copy, f.item); err != nil || !ok {
		t.Fatalf("initial checkpoint adoption = %v, %v", ok, err)
	}
	appendRecord(t, f, "new checkpoint content")
	cp := manualCheckpoint(t, ctx, live, f)
	cp.Claim.CopyID = "different-copy"
	f.hub.state.Checkpoints[cp.ID] = cp
	// Force a replacement baseline without changing the source bytes. An old
	// dependency removed from the adapter closure cannot be silently retained.
	ls := livesync.LedgerStore{Dir: live.dir}
	ledger := mustLedger(t, live, f)
	ledger.Baseline.Dependencies = []livesync.DependencyRef{{Logical: "removed-companion", RawSHA256: "old"}}
	if err := ls.Save(f.hub.state.ID, ledger); err != nil {
		t.Fatal(err)
	}
	if err := live.sendDelta(ctx, "tok", live.store, f.hub.state, f.copy, f.item); !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("foreign checkpoint must not repair a ledger: %v", err)
	}
	if got := mustLedger(t, live, f); got.Baseline.CheckpointID != original.ID || len(got.Baseline.Dependencies) != 1 {
		t.Fatalf("failed repair must keep the durable ledger: %+v", got)
	}
}
