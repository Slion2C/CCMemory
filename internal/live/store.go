package livesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/lineage"
)

// FileDigest returns the SHA-256 of a file's bytes, the CAS address of the file.
func FileDigest(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

// TaskStore persists delta tasks in one directory. Each task has a JSON record
// plus its scope and manifest files. Acknowledged tasks are removed.
type TaskStore struct{ Dir string }

// Save writes the task record atomically.
func (s TaskStore) Save(t DeltaTask) error {
	if err := validateDeltaTask(t, s.Dir); err != nil {
		return err
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(s.Dir, t.ID+".json"), raw)
}

// Load returns every pending task. A corrupt record stops loading, so a
// damaged task is never silently dropped or replayed with other content.
func (s TaskStore) Load() ([]DeltaTask, error) {
	paths, err := filepath.Glob(filepath.Join(s.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	out := make([]DeltaTask, 0, len(paths))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var t DeltaTask
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("增量任务记录损坏：%w", err)
		}
		if err := validateDeltaTask(t, s.Dir); err != nil {
			return nil, fmt.Errorf("增量依赖任务记录损坏：%w", err)
		}
		out = append(out, t)
	}
	return out, nil
}

// Remove deletes a task and its files. Missing files are not an error.
func (s TaskStore) Remove(t DeltaTask) error {
	var errs []error
	for _, path := range []string{filepath.Join(s.Dir, t.ID+".json"), t.ScopePath, t.ManifestPath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ExecuteDelta uploads a planned delta. fence runs before every upload, so
// work planned under an old lease never reaches the Hub. The scope object goes
// first and the manifest last. A failed upload leaves the task at its last
// durable state, and the next call replays the same files with the same digests.
func ExecuteDelta(ctx context.Context, store ObjectStore, fence func(context.Context) error, ts TaskStore, t DeltaTask) (DeltaTask, error) {
	if err := validateDeltaTask(t, ts.Dir); err != nil {
		return t, err
	}
	if t.State == StatePlanned {
		for i := range t.DependencyObjects {
			object := &t.DependencyObjects[i]
			if object.Uploaded {
				continue
			}
			if err := fence(ctx); err != nil {
				return t, err
			}
			if err := verifyDependencyObject(ctx, *object); err != nil {
				return t, err
			}
			got, err := store.PutFile(ctx, DependencyKind, object.Path)
			if err != nil {
				return t, err
			}
			if got != object.SHA256 {
				return t, ErrObjectDigest
			}
			object.Uploaded = true
			if err := ts.Save(t); err != nil {
				return t, err
			}
		}

		if err := fence(ctx); err != nil {
			return t, err
		}
		got, err := store.PutFile(ctx, DeltaScopeKind, t.ScopePath)
		if err != nil {
			return t, err
		}
		if got != t.Manifest.ScopeSHA256 {
			return t, ErrObjectDigest
		}
		t.State = StateScopeUploaded
		if err := ts.Save(t); err != nil {
			return t, err
		}
	}
	if t.State == StateScopeUploaded {
		if err := fence(ctx); err != nil {
			return t, err
		}
		got, err := store.PutFile(ctx, DeltaKind, t.ManifestPath)
		if err != nil {
			return t, err
		}
		if got != t.ManifestSHA256 {
			return t, ErrObjectDigest
		}
		t.State = StateManifestUploaded
		if err := ts.Save(t); err != nil {
			return t, err
		}
	}
	// The task stays at manifest-uploaded until CommitDelta advances the cursor.
	return t, nil
}

// ProjectionStore keeps, per source, the projection state and the one envelope
// that is planned but not yet acknowledged.
type ProjectionStore struct{ Dir string }

func (s ProjectionStore) stem(sourceKey string) string {
	return filepath.Join(s.Dir, digest(sourceKey))
}

// LoadState returns the saved position, or the empty position of a new source.
func (s ProjectionStore) LoadState(sourceKey string) (ProjectionState, error) {
	raw, err := os.ReadFile(s.stem(sourceKey) + ".state.json")
	if errors.Is(err, os.ErrNotExist) {
		return ProjectionState{SourceKey: sourceKey}, nil
	}
	if err != nil {
		return ProjectionState{}, err
	}
	var st ProjectionState
	if err := json.Unmarshal(raw, &st); err != nil {
		return ProjectionState{}, fmt.Errorf("投影位置记录损坏：%w", err)
	}
	if st.SourceKey != sourceKey {
		return ProjectionState{}, fmt.Errorf("投影位置记录属于其他源")
	}
	return st, nil
}

// SaveState writes the projection position atomically.
func (s ProjectionStore) SaveState(st ProjectionState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return atomicfile.Write(s.stem(st.SourceKey)+".state.json", raw)
}

// SavePending stores an envelope before its first upload. Its bytes are kept, so
// a replay after a lost ACK sends the same object.
func (s ProjectionStore) SavePending(b ProjectionBatch) (string, error) {
	raw, err := b.Marshal()
	if err != nil {
		return "", err
	}
	path := s.stem(b.SourceKey) + ".pending.json"
	return path, atomicfile.Write(path, raw)
}

// LoadPending returns the pending envelope for a source, if one exists.
func (s ProjectionStore) LoadPending(sourceKey string) (ProjectionBatch, string, bool, error) {
	path := s.stem(sourceKey) + ".pending.json"
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ProjectionBatch{}, "", false, nil
	}
	if err != nil {
		return ProjectionBatch{}, "", false, err
	}
	var b ProjectionBatch
	if err := json.Unmarshal(raw, &b); err != nil {
		return ProjectionBatch{}, "", false, fmt.Errorf("待确认投影记录损坏：%w", err)
	}
	return b, path, true, nil
}

// SavePublish stores the live.publish request of a pending envelope. Callers
// save it before the envelope, so a pending file always has its request. The
// request is kept byte for byte, so a replay after a lost ACK sends it again.
func (s ProjectionStore) SavePublish(sourceKey string, q lineage.Request) error {
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return atomicfile.Write(s.stem(sourceKey)+".publish.json", raw)
}

// LoadPublish returns the saved live.publish request, if one exists.
func (s ProjectionStore) LoadPublish(sourceKey string) (lineage.Request, bool, error) {
	raw, err := os.ReadFile(s.stem(sourceKey) + ".publish.json")
	if errors.Is(err, os.ErrNotExist) {
		return lineage.Request{}, false, nil
	}
	if err != nil {
		return lineage.Request{}, false, err
	}
	var q lineage.Request
	if err := json.Unmarshal(raw, &q); err != nil {
		return lineage.Request{}, false, fmt.Errorf("待发布投影请求损坏：%w", err)
	}
	return q, true, nil
}

// ClearPending removes the pending envelope and its publish request after the
// ACK is durable, or when the envelope is discarded.
func (s ProjectionStore) ClearPending(sourceKey string) error {
	var errs []error
	for _, path := range []string{s.stem(sourceKey) + ".pending.json", s.stem(sourceKey) + ".publish.json", s.stem(sourceKey) + ".upload-ack.json"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ErrPublishMismatch means a publish request does not describe the envelope it
// is sent with.
var ErrPublishMismatch = errors.New("发布请求与投影信封不一致")

// SendProjection uploads a pending envelope, publishes the live batch that names
// it, and applies the ACK. The cursor moves only after publish returns nil. If
// publish fails after the upload, the pending file and request stay, and the
// next call resends the same request. The state is saved before the pending
// file is removed, so a crash between the two steps sees an applied ACK.
func SendProjection(ctx context.Context, store ObjectStore, fence func(context.Context) error, publish PublishFunc, ps ProjectionStore, state ProjectionState, b ProjectionBatch, pendingPath string, q lineage.Request) (ProjectionState, error) {
	if q.Live == nil || q.Live.BatchID != b.BatchID || q.Live.Kind != lineage.KindProjection {
		return state, ErrPublishMismatch
	}
	if err := fence(ctx); err != nil {
		return state, err
	}
	want, err := FileDigest(pendingPath)
	if err != nil {
		return state, err
	}
	if q.Live.Object.SHA256 != want {
		return state, ErrPublishMismatch
	}
	uploaded, err := ps.objectAcked(b.SourceKey, b.BatchID, want)
	if err != nil {
		return state, err
	}
	if !uploaded {
		got, err := store.PutFile(ctx, ProjectionKind, pendingPath)
		if err != nil {
			return state, err
		}
		if got != want {
			return state, ErrObjectDigest
		}
		// A request-level scheduler may yield before publish. Save this ACK
		// first, or generic stores would upload the object on every retry and
		// never reach the following request.
		if err := ps.saveObjectAck(b.SourceKey, b.BatchID, want); err != nil {
			return state, err
		}
	}
	if err := fence(ctx); err != nil {
		return state, err
	}
	if err := publish(ctx, q); err != nil {
		return state, err
	}
	next, err := ApplyAck(state, b)
	if err != nil {
		return state, err
	}
	if err := ps.SaveState(next); err != nil {
		return state, err
	}
	return next, ps.ClearPending(b.SourceKey)
}

// LocalGCResult reports the local artifacts one collection pass removed.
type LocalGCResult struct {
	// StagedDependencyObjects counts dependency-objects/*.staged files.
	StagedDependencyObjects int
	// BlobCursors counts finished or expired upload cursor files.
	BlobCursors int
	// BlobRetryRecords counts throttle records removed beside those cursors.
	BlobRetryRecords int
}

// CollectStagedDependencyObjects removes sanitized dependency copies that no
// pending delta task references any more.
//
// A staged object is shared: CommitDelta deliberately leaves it because another
// pending task may still name it. Only the persisted task set can prove that no
// task does. Any unreadable or invalid task stops the pass, because deleting
// files without a complete reference set would corrupt pending work. Files
// younger than minAge are kept regardless: a preparation in another goroutine
// writes the staged object before the worker saves its task, so age is the
// second guard against deleting an object that is about to be referenced.
func (s TaskStore) CollectStagedDependencyObjects(ctx context.Context, now time.Time, minAge time.Duration) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	objectsDir := filepath.Join(s.Dir, "dependency-objects")
	entries, err := os.ReadDir(objectsDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	// The task set is the only reference authority. A partial set is unusable.
	tasks, err := s.Load()
	if err != nil {
		return 0, err
	}
	referenced := map[string]bool{}
	for _, task := range tasks {
		for _, object := range task.DependencyObjects {
			if object.Path == "" {
				continue
			}
			abs, err := filepath.Abs(object.Path)
			if err != nil {
				return 0, err
			}
			referenced[filepath.Clean(abs)] = true
		}
	}
	removed := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".staged") {
			continue
		}
		path := filepath.Join(objectsDir, entry.Name())
		abs, err := filepath.Abs(path)
		if err != nil {
			return removed, err
		}
		if referenced[filepath.Clean(abs)] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return removed, err
		}
		if !info.Mode().IsRegular() || now.Sub(info.ModTime()) < minAge {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// BlobCursorStore keeps the durable step cursors of scheduled Blob uploads. Each
// cursor is content-addressed JSON with a sibling *.retry.json throttle record.
type BlobCursorStore struct{ Dir string }

// blobCursorHeader is the part of hubclient.BlobUploadCursor this package needs
// to decide whether a cursor can still advance an upload. The JSON field names
// mirror that durable format; a malformed or unknown-shaped file is retained
// because it may still belong to a running upload.
type blobCursorHeader struct {
	Phase     string    `json:"phase"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// CollectFinished removes upload cursors that can no longer advance: one whose
// upload is already done, or one whose Hub expiry has passed. A cursor that is
// still active, malformed, symlinked or unreadable is retained. Removing a
// finished cursor costs at most a dedupe init on the next attempt and never
// resends object bytes. The sibling throttle record is removed with its cursor;
// an orphan record alone is left for the operator because this pass only proves
// the cursor file's state.
func (s BlobCursorStore) CollectFinished(ctx context.Context, now time.Time) (LocalGCResult, error) {
	var result LocalGCResult
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		base := strings.TrimSuffix(name, ".json")
		// Cursor files are named by the object digest. The *.retry.json siblings
		// and any unknown files do not match a content hash.
		if !lineage.ValidHash(base) {
			continue
		}
		path := filepath.Join(s.Dir, name)
		info, err := entry.Info()
		if err != nil {
			return result, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return result, err
		}
		var cursor blobCursorHeader
		if err := json.Unmarshal(raw, &cursor); err != nil {
			// Unknown format: never guess that it is safe to delete.
			continue
		}
		finished := cursor.Phase == "done" || (!cursor.ExpiresAt.IsZero() && !now.Before(cursor.ExpiresAt))
		if !finished {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
		result.BlobCursors++
		retryPath := strings.TrimSuffix(path, ".json") + ".retry.json"
		if err := os.Remove(retryPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		} else if err == nil {
			result.BlobRetryRecords++
		}
	}
	return result, nil
}
