package runnerengine

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/live"
)

// countingStore counts object uploads without charging a budget, so a test can
// assert that a consumed preparation actually advanced the baseline.
type countingStore struct {
	livesync.ObjectStore
	uploads atomic.Int32
}

func (s *countingStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	s.uploads.Add(1)
	return s.ObjectStore.PutFile(ctx, kind, path)
}

// TestTurnActiveIncludesYieldedChannels proves a pass that queued a background
// preparation stays schedulable. Without these flags, a restart's persisted task
// would wait for the full DeltaInterval because the native signature is unchanged
// and no debounce is due.
func TestTurnActiveIncludesYieldedChannels(t *testing.T) {
	l := newSchedWorker(t.TempDir(), 1<<30, &schedClock{schedT0})
	for name, mark := range map[string]func(*sourceTrack){
		"canonical":  func(tr *sourceTrack) { tr.canonYielded = true },
		"delta":      func(tr *sourceTrack) { tr.deltaYielded = true },
		"projection": func(tr *sourceTrack) { tr.projYielded = true },
	} {
		t.Run(name, func(t *testing.T) {
			tr := &sourceTrack{}
			mark(tr)
			turn := &liveTurn{now: schedT0, tr: tr}
			if !l.turnActive(turn) {
				t.Fatalf("a yielded %s preparation left the turn idle", name)
			}
		})
	}
	idle := &liveTurn{now: schedT0, tr: &sourceTrack{}}
	if l.turnActive(idle) {
		t.Fatal("a genuinely idle turn must stay a pure in-memory skip")
	}
}

// TestRestartPendingBaselinePreparationWakeIsConsumed is the P0-8 regression: a
// restarted worker finds the persisted baseline task, queues its verification
// preparation and yields. The preparation wake must consume it at the same
// debounce instant; waiting for DeltaInterval would stall a durable upload.
func TestRestartPendingBaselinePreparationWakeIsConsumed(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.DeltaInterval = time.Hour
	f.cfg.LiveBootstrap = true
	ctx := context.Background()
	hub := &baselineHub{growthHub: f.hub}
	// A first process freezes the candidate and exits before any object upload.
	first := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, first, f)
	if _, err := first.freezeBaseline(ctx, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("freeze the durable baseline task: %v", err)
	}
	if !first.pendingBaselineTask(f.hub.state.ID) {
		t.Fatal("the frozen task must be durable for the restart")
	}

	// The restart has no in-memory track. The fixed clock proves only the
	// preparation wake can resume the task: no debounce may elapse.
	store := &countingStore{ObjectStore: newRecordingStore()}
	live := baselineLive(t, f, hub, store, new(int))
	now := t0UTC()
	live.clock = func() time.Time { return now }
	live.Offer("tok", f.hub.snapshot())
	live.tick(ctx)
	track := live.trackOf(f.hub.state.ID)
	if !track.deltaYielded {
		t.Fatal("the admitting pass queued a baseline preparation but left the delta channel idle")
	}
	if store.uploads.Load() != 0 {
		t.Fatal("the admitting pass must yield before uploading anything")
	}
	if !live.pendingBaselineTask(f.hub.state.ID) {
		t.Fatal("the admitting pass committed a task it never consumed")
	}

	// The background verification finished and woke the worker. Consume it on that
	// wake without advancing the debounce clock.
	if err := live.waitPreparations(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-live.prepReady:
	case <-time.After(time.Second):
		t.Fatal("a completed baseline preparation did not wake the live worker")
	}
	woke := time.Now()
	live.tick(ctx)
	if store.uploads.Load() == 0 {
		t.Fatal("the preparation wake was dropped as an idle pass; the durable baseline made no progress")
	}
	if elapsed := time.Since(woke); elapsed > 2*time.Second {
		t.Fatalf("the wake took %s; it must not wait for the delta interval", elapsed)
	}
}

// TestIdleDependencyPollFailureWritesDiagnosticsImmediately is the P1-12
// regression: a companion-inventory failure on a session whose main file did not
// change must be visible in status-*.json at once, not after a diagnostic period.
func TestIdleDependencyPollFailureWritesDiagnosticsImmediately(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	ctx := context.Background()
	now := t0UTC()
	live.clock = func() time.Time { return now }
	live.Offer("tok", f.hub.snapshot())
	// The first pass observes the fixture's initial change and writes diagnostics.
	live.tick(ctx)
	statusPath := live.statusPath(f.hub.state.ID)
	before, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("initial diagnostics were not written: %v", err)
	}

	// The main transcript stays unchanged; only the companion inventory root is
	// replaced by a plain file, so the low-frequency dependency poll fails.
	sessionDir := filepath.Join(filepath.Dir(f.file), f.item.ID)
	if info, statErr := os.Stat(sessionDir); statErr == nil && info.IsDir() {
		if removeErr := os.RemoveAll(sessionDir); removeErr != nil {
			t.Fatal(removeErr)
		}
	}
	if err := os.WriteFile(sessionDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	live.trackOf(f.hub.state.ID).dependencyNext = time.Time{}
	now = now.Add(2 * time.Second)
	live.tick(ctx)

	after, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("idle dependency failure wrote no diagnostics: %v", err)
	}
	if after.ModTime().Equal(before.ModTime()) && after.Size() == before.Size() {
		t.Fatal("an idle dependency failure left status-*.json untouched")
	}
	status, err := live.loadLiveStatus(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Delta.Error == "" {
		t.Fatalf("dependency failure missing from the delta diagnostics: %+v", status.Delta)
	}
	if status.Canonical.Error != "" {
		t.Fatalf("a companion failure leaked into the canonical row: %+v", status.Canonical)
	}
}
