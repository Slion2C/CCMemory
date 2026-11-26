package runnerengine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions/lineage"
)

// cacheTestTask creates a minimal legacy-shaped delta task (LocalVersion zero)
// with its payload files, so TaskStore.Save/Remove accept it.
func cacheTestTask(t *testing.T, dir, source string, legacyExact bool) livesync.DeltaTask {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := "task-" + source
	scope := filepath.Join(dir, id+".scope")
	manifest := filepath.Join(dir, id+".manifest")
	for _, path := range []string{scope, manifest} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	task := livesync.DeltaTask{ID: id, SourceKey: source, State: livesync.StatePlanned, ScopePath: scope, ManifestPath: manifest,
		// Legacy exact-head shape; a prefix-fenced task changes FenceMode below.
		Publish: &lineage.Request{Live: &lineage.LivePublish{}}}
	if !legacyExact {
		task.Publish.Live.FenceMode = lineage.LiveFenceModePrefix
	}
	return task
}

// P1-14: the in-memory deltas/ facts stay consistent with a TaskStore that wrote
// or removed a task outside this worker (tests, operator tooling, another
// process): directory metadata invalidates the cached generation.
func TestDeltaTaskCacheMatchesDiskSaveAndRemove(t *testing.T) {
	live := &LiveSync{dir: t.TempDir()}
	dir := filepath.Join(live.dir, "deltas")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ts := livesync.TaskStore{Dir: dir}
	if live.pendingDeltaTasks("lin-a") {
		t.Fatal("an empty task directory reported pending work")
	}
	if live.legacyLiveOutbox("lin-a") {
		t.Fatal("an empty task directory reported a legacy outbox")
	}
	// Directory mtime has a finite resolution; keep the create clearly newer.
	time.Sleep(20 * time.Millisecond)
	task := cacheTestTask(t, dir, "lin-a", true)
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}
	// Directory mtime has a finite (and on some Windows CI filesystems coarse)
	// resolution. Make each external mutation a distinct generation explicitly;
	// that is the metadata contract this cache documents.
	touchTaskDir(t, dir)
	if !live.pendingDeltaTasks("lin-a") {
		t.Fatal("a saved task did not become visible through the cache")
	}
	if !live.legacyLiveOutbox("lin-a") {
		t.Fatal("a legacy exact-head task must still gate canonical history")
	}
	if live.pendingDeltaTasks("lin-b") || live.legacyLiveOutbox("lin-b") {
		t.Fatal("one lineage's task leaked into another lineage's facts")
	}
	if err := ts.Remove(task); err != nil {
		t.Fatal(err)
	}
	touchTaskDir(t, dir)
	if live.pendingDeltaTasks("lin-a") || live.legacyLiveOutbox("lin-a") {
		t.Fatal("a removed task stayed visible through the cache")
	}
}

// touchTaskDir gives the deltas directory a clearly newer mtime so a filesystem
// with coarse timestamp resolution still exposes a new generation to the cache.
func touchTaskDir(t *testing.T, dir string) {
	t.Helper()
	stamp := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(dir, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

// P1-14: a newer task with a prefix-fenced publish request is not a legacy
// exact-head outbox.
func TestDeltaTaskCacheDistinguishesLegacyOutboxes(t *testing.T) {
	live := &LiveSync{dir: t.TempDir()}
	dir := filepath.Join(live.dir, "deltas")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ts := livesync.TaskStore{Dir: dir}
	task := cacheTestTask(t, dir, "lin-prefix", false)
	task.Publish.Live.FenceMode = lineage.LiveFenceModePrefix
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}
	if !live.pendingDeltaTasks("lin-prefix") {
		t.Fatal("a prefix-fenced task is still pending work")
	}
	if live.legacyLiveOutbox("lin-prefix") {
		t.Fatal("a prefix-fenced task must not impose the legacy canonical barrier")
	}
}

// P1-14: baseline task existence is cached per lineage and invalidated by the
// save/remove hooks; an externally written or removed file is detected by the
// file stamp.
func TestBaselineTaskCacheMatchesDisk(t *testing.T) {
	live := &LiveSync{dir: t.TempDir()}
	id := "lin-baseline"
	if live.pendingBaselineTask(id) {
		t.Fatal("a missing baseline task reported pending")
	}
	path := live.baselineTaskPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !live.pendingBaselineTask(id) {
		t.Fatal("a corrupt baseline task must still count as pending backlog")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if live.pendingBaselineTask(id) {
		t.Fatal("a removed baseline task stayed pending in the cache")
	}
}
