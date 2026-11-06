package runnerengine

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// manualCheckpoint makes a full checkpoint of the fixture's copy the way a manual
// save does: capture once and keep that snapshot's identity. The liveHub then
// stores it, which the fake liveHub models with its authoritative checkpoint map.
func manualCheckpoint(t *testing.T, ctx context.Context, live *LiveSync, f persistFixture) lineage.Checkpoint {
	t.Helper()
	s := f.hub.state
	r := runner.ProtocolReceipt{LineageID: s.ID, Copy: f.copy, Claim: s.Lease.Claim, Run: lineage.Run{ID: s.Lease.RunID, Runtime: s.Lease.Runtime, CopyID: f.copy.ID}}
	cp, err := live.protocol.Capture(ctx, r, "live")
	if err != nil {
		t.Fatal(err)
	}
	if cp.ID == "" {
		cp.ID, err = runner.NewCheckpointID()
		if err != nil {
			t.Fatal(err)
		}
	}
	cp.Claim = r.Claim
	if s.Checkpoints == nil {
		s.Checkpoints = map[string]lineage.Checkpoint{}
	}
	s.Checkpoints[cp.ID] = cp
	f.hub.state = s
	if f.hub.checkpoints == nil {
		f.hub.checkpoints = map[string]bool{}
	}
	f.hub.checkpoints[cp.ID] = true
	return cp
}

// A manual full checkpoint the liveHub stores, verified locally, starts the live ledger
// when live capture has no bootstrap. The next appended record then goes out as a
// delta rebase that names that checkpoint.
func TestManualCheckpointStartsLiveLedgerWithoutBootstrap(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	cp := manualCheckpoint(t, ctx, live, f)

	if err := live.syncLease(ctx, t0, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, t0.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("adopting the manual checkpoint must succeed: %v", err)
	}
	ledger := mustLedger(t, live, f)
	if ledger.Baseline.CheckpointID != cp.ID || ledger.Offset != cp.NativeCut.Offset {
		t.Fatalf("ledger = %+v, want checkpoint %s at %d", ledger.Baseline, cp.ID, cp.NativeCut.Offset)
	}

	appendRecord(t, f, "record after the manual checkpoint")
	now := t0.Add(4 * time.Minute)
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if got := mustLedger(t, live, f).Offset; got != mustSize(t, f.file) {
		t.Fatalf("delta cursor %d, file %d", got, mustSize(t, f.file))
	}
	rebased := false
	for _, q := range f.hub.livePublishes {
		if q.Live.Kind == lineage.KindDelta && q.Live.Rebase && q.Live.BaselineCheckpointID == cp.ID {
			rebased = true
		}
	}
	if !rebased {
		t.Fatal("the first delta must be a rebase naming the manual checkpoint")
	}
}

// A checkpoint whose frozen bytes no longer match the native file before the cut is
// not adopted. The delta reports that a baseline is needed and uploads nothing.
func TestCheckpointWithChangedNativePrefixIsNotAdopted(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	manualCheckpoint(t, ctx, live, f)

	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), "message 0", "mexsage 0", 1)) // same size, valid JSON, different bytes before the cut
	if err := os.WriteFile(f.file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, t0, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	err = live.syncLease(ctx, t0.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("a checkpoint that does not match the file must not be adopted: %v", err)
	}
	if _, ok, _ := (livesync.LedgerStore{Dir: live.dir}).Load(f.hub.state.ID); ok {
		t.Fatal("no ledger may be written from an unverified checkpoint")
	}
	for _, q := range f.hub.livePublishes {
		if q.Live.Kind == lineage.KindDelta {
			t.Fatal("no delta may be published without an adopted baseline")
		}
	}
}

// A checkpoint of another copy is never adopted, even when the liveHub stores it.
func TestCheckpointOfAnotherCopyIsNotAdopted(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	cp := manualCheckpoint(t, ctx, live, f)
	s := f.hub.state
	other := s.Checkpoints[cp.ID]
	other.Claim.CopyID = "some-other-copy"
	s.Checkpoints[cp.ID] = other
	f.hub.state = s

	if err := live.syncLease(ctx, t0, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	err := live.syncLease(ctx, t0.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("another copy's checkpoint must not start this ledger: %v", err)
	}
}

// A dependency that changes between the closure scan and the upload is refused. It
// must not be uploaded under the digest and size planned for the old bytes.
func TestDependencyChangedAfterPlanIsRefused(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	path := f.file + ".companion"
	original := []byte(`{"text":"original companion"}`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, err := livesync.FileDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file changes after it was planned.
	if err := os.WriteFile(path, []byte(`{"text":"changed after the plan, different length"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newRecordingStore()
	_, err = live.uploadDependencies(context.Background(), store, func(context.Context) error { return nil }, []depCandidate{{
		ref: livesync.DependencyRef{Logical: "companion.json", RawSHA256: sha, Size: int64(len(original))}, path: path,
	}})
	if err == nil {
		t.Fatal("a companion changed after planning must fail closed")
	}
	if len(store.objects) != 0 {
		t.Fatal("nothing may be uploaded for a companion that changed")
	}
}
