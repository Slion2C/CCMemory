package livesync

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeGCFile(t *testing.T, path string, raw []byte, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", filepath.Base(path), err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("expected %s to be removed", filepath.Base(path))
	}
}

// TestCollectStagedDependencyObjectsKeepsReferencedAndRecent pins the safety
// rules of the local staged-object GC: a file named by a pending task survives
// regardless of age, an unreferenced file older than the guard is removed, a
// recent orphan is kept for an in-flight preparation, and a non-staged file is
// never touched.
func TestCollectStagedDependencyObjectsKeepsReferencedAndRecent(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts, _, _, task := versionedDependencyTask(t)
	objectsDir := filepath.Join(ts.Dir, "dependency-objects")
	old := now.Add(-2 * time.Hour)

	// Referenced objects are old on purpose: age must not override a reference.
	for _, object := range task.DependencyObjects {
		if err := os.Chtimes(object.Path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	orphanOld := filepath.Join(objectsDir, strings.Repeat("1", 64)+".staged")
	orphanRecent := filepath.Join(objectsDir, strings.Repeat("2", 64)+".staged")
	otherFile := filepath.Join(objectsDir, "operator-note.txt")
	writeGCFile(t, orphanOld, []byte("old orphan"), old)
	writeGCFile(t, orphanRecent, []byte("recent orphan"), now)
	writeGCFile(t, otherFile, []byte("not staged"), old)

	removed, err := ts.CollectStagedDependencyObjects(ctx, now, time.Hour)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	for _, object := range task.DependencyObjects {
		mustExist(t, object.Path)
	}
	mustNotExist(t, orphanOld)
	mustExist(t, orphanRecent)
	mustExist(t, otherFile)
	// A second pass is idempotent and finds nothing else to remove.
	if removed, err = ts.CollectStagedDependencyObjects(ctx, now, time.Hour); err != nil || removed != 0 {
		t.Fatalf("second pass = %d, %v; want 0, nil", removed, err)
	}
}

// TestCollectStagedDependencyObjectsRefusesPartialReferenceSet proves a corrupt
// or unreadable task set stops collection before any file is removed: without
// the complete set the GC cannot know what is still referenced.
func TestCollectStagedDependencyObjectsRefusesPartialReferenceSet(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts := TaskStore{Dir: t.TempDir()}
	objectsDir := filepath.Join(ts.Dir, "dependency-objects")
	orphan := filepath.Join(objectsDir, strings.Repeat("3", 64)+".staged")
	writeGCFile(t, orphan, []byte("orphan"), now.Add(-2*time.Hour))
	writeGCFile(t, filepath.Join(ts.Dir, "broken.json"), []byte(`{"id":`), now)

	removed, err := ts.CollectStagedDependencyObjects(ctx, now, time.Hour)
	if err == nil {
		t.Fatal("collection with a corrupt task set must fail closed")
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	mustExist(t, orphan)
}

// TestCollectStagedDependencyObjectsWithoutDirectory proves an absent
// dependency-objects directory is not an error.
func TestCollectStagedDependencyObjectsWithoutDirectory(t *testing.T) {
	ts := TaskStore{Dir: t.TempDir()}
	removed, err := ts.CollectStagedDependencyObjects(context.Background(), time.Now(), time.Hour)
	if err != nil || removed != 0 {
		t.Fatalf("missing directory = %d, %v; want 0, nil", removed, err)
	}
}

// TestCollectBlobUploadCursorsRemovesDoneAndExpiredOnly pins the cursor GC:
// finished and expired cursors are removed with their throttle record, while an
// active, freshly initialized, malformed or incorrectly named file is retained.
func TestCollectBlobUploadCursorsRemovesDoneAndExpiredOnly(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	dir := filepath.Join(t.TempDir(), "blob-cursors")
	store := BlobCursorStore{Dir: dir}
	name := func(prefix string) string { return filepath.Join(dir, strings.Repeat(prefix, 64)+".json") }

	donePath := name("a")
	writeGCFile(t, donePath, []byte(`{"version":1,"phase":"done","sha256":"aa"}`), now)
	// A throttle record beside the cursor must be removed with it.
	doneRetry := strings.TrimSuffix(donePath, ".json") + ".retry.json"
	writeGCFile(t, doneRetry, []byte(`{"version":1,"attempts":2}`), now)

	expiredPath := name("b")
	expiredRaw, _ := json.Marshal(map[string]any{"version": 1, "phase": "parts", "expiresAt": now.Add(-time.Second).UTC()})
	writeGCFile(t, expiredPath, expiredRaw, now)

	activePath := name("c")
	activeRaw, _ := json.Marshal(map[string]any{"version": 1, "phase": "parts", "expiresAt": now.Add(time.Hour).UTC()})
	writeGCFile(t, activePath, activeRaw, now)

	initPath := name("d")
	writeGCFile(t, initPath, []byte(`{"version":1,"phase":"init"}`), now)

	malformedPath := name("e")
	writeGCFile(t, malformedPath, []byte(`not json`), now)

	// A throttle record without its cursor is not a cursor and is left alone.
	orphanRetry := filepath.Join(dir, strings.Repeat("f", 64)+".retry.json")
	writeGCFile(t, orphanRetry, []byte(`{"version":1,"attempts":1}`), now)
	unrelated := filepath.Join(dir, "operator-note.json")
	writeGCFile(t, unrelated, []byte(`{"phase":"done"}`), now)

	result, err := store.CollectFinished(ctx, now)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if result.BlobCursors != 2 || result.BlobRetryRecords != 1 {
		t.Fatalf("result = %+v, want 2 cursors and 1 retry record", result)
	}
	mustNotExist(t, donePath)
	mustNotExist(t, doneRetry)
	mustNotExist(t, expiredPath)
	mustExist(t, activePath)
	mustExist(t, initPath)
	mustExist(t, malformedPath)
	mustExist(t, orphanRetry)
	mustExist(t, unrelated)
	// Idempotent second pass.
	if result, err = store.CollectFinished(ctx, now); err != nil || result.BlobCursors != 0 || result.BlobRetryRecords != 0 {
		t.Fatalf("second pass = %+v, %v; want empty", result, err)
	}
}

// TestCollectBlobUploadCursorsWithoutDirectory proves an absent cursor directory
// is not an error.
func TestCollectBlobUploadCursorsWithoutDirectory(t *testing.T) {
	store := BlobCursorStore{Dir: filepath.Join(t.TempDir(), "missing")}
	result, err := store.CollectFinished(context.Background(), time.Now())
	if err != nil || result.BlobCursors != 0 || result.BlobRetryRecords != 0 {
		t.Fatalf("missing directory = %+v, %v; want empty", result, err)
	}
}
