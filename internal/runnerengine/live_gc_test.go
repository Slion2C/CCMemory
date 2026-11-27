package runnerengine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeLiveGCFixture(t *testing.T, path string, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

// TestLiveCollectLocalGarbageReclaimsStagedAndFinishedCursors proves the wired
// collection pass removes an unreferenced, old staged dependency object and a
// finished upload cursor in one pass.
func TestLiveCollectLocalGarbageReclaimsStagedAndFinishedCursors(t *testing.T) {
	dir := t.TempDir()
	live := &LiveSync{dir: dir}
	now := time.Now()
	stagedDir := filepath.Join(dir, "deltas", "dependency-objects")
	orphan := filepath.Join(stagedDir, strings.Repeat("7", 64)+".staged")
	writeLiveGCFixture(t, orphan, now.Add(-2*time.Hour))
	cursorDir := filepath.Join(dir, "blob-cursors")
	cursor := filepath.Join(cursorDir, strings.Repeat("8", 64)+".json")
	writeLiveGCFixture(t, cursor, now)
	if err := os.WriteFile(cursor, []byte(`{"version":1,"phase":"done"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	live.collectLocalGarbage(context.Background(), now)
	if _, err := os.Lstat(orphan); err == nil {
		t.Fatal("unreferenced old staged dependency object was not reclaimed")
	}
	if _, err := os.Lstat(cursor); err == nil {
		t.Fatal("finished upload cursor was not reclaimed")
	}
}

// TestLiveCollectLocalGarbageUsesLowFrequencyCadence proves the pass follows the
// configured cadence instead of running on every one-second tick, and that a
// recent orphan is preserved by the age guard.
func TestLiveCollectLocalGarbageUsesLowFrequencyCadence(t *testing.T) {
	dir := t.TempDir()
	live := &LiveSync{dir: dir}
	now := time.Now()
	// The first pass consumes the zero deadline.
	live.collectLocalGarbage(context.Background(), now)

	stagedDir := filepath.Join(dir, "deltas", "dependency-objects")
	orphan := filepath.Join(stagedDir, strings.Repeat("9", 64)+".staged")
	writeLiveGCFixture(t, orphan, now.Add(-2*time.Hour))
	// A tick one second later must not rescan the staged directory.
	live.collectLocalGarbage(context.Background(), now.Add(time.Second))
	if _, err := os.Lstat(orphan); err != nil {
		t.Fatal("staged object was reclaimed before the collection cadence elapsed")
	}
	// After the cadence the old orphan is reclaimed.
	live.collectLocalGarbage(context.Background(), now.Add(liveGCCadence+time.Second))
	if _, err := os.Lstat(orphan); err == nil {
		t.Fatal("old unreferenced staged object survived the next collection cadence")
	}

	// A recent orphan must survive even when the cadence fires: a preparation may
	// still be about to save its task.
	recent := filepath.Join(stagedDir, strings.Repeat("a", 64)+".staged")
	writeLiveGCFixture(t, recent, time.Now())
	live.collectLocalGarbage(context.Background(), now.Add(2*liveGCCadence+2*time.Second))
	if _, err := os.Lstat(recent); err != nil {
		t.Fatal("recent orphan was reclaimed before the staged age guard")
	}
}

// TestLiveTickRunsLocalCollection proves the 1s worker tick actually invokes the
// collection pass on its first pass, so the GC is wired and not just callable.
func TestLiveTickRunsLocalCollection(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	ctx := context.Background()
	now := t0UTC()
	live.clock = func() time.Time { return now }
	orphan := filepath.Join(live.deltaTaskDir(), "dependency-objects", strings.Repeat("b", 64)+".staged")
	writeLiveGCFixture(t, orphan, now.Add(-2*time.Hour))
	live.Offer("tok", f.hub.snapshot())
	live.tick(ctx)
	if _, err := os.Lstat(orphan); err == nil {
		t.Fatal("tick did not run the local collection pass")
	}
}
