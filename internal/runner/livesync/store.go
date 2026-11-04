package livesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/atomicfile"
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
	if t.State == StatePlanned {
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
	if t.State == StateManifestUploaded {
		t.State = StateAcked
		if err := ts.Remove(t); err != nil {
			return t, err
		}
	}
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

// ClearPending removes the pending envelope after its ACK is durable.
func (s ProjectionStore) ClearPending(sourceKey string) error {
	err := os.Remove(s.stem(sourceKey) + ".pending.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// SendProjection uploads a pending envelope and applies its ACK. The state is
// saved before the pending file is removed, so a crash between the two steps
// makes the next call see an already-applied ACK and do nothing.
func SendProjection(ctx context.Context, store ObjectStore, fence func(context.Context) error, ps ProjectionStore, state ProjectionState, b ProjectionBatch, pendingPath string) (ProjectionState, error) {
	if err := fence(ctx); err != nil {
		return state, err
	}
	want, err := FileDigest(pendingPath)
	if err != nil {
		return state, err
	}
	got, err := store.PutFile(ctx, ProjectionKind, pendingPath)
	if err != nil {
		return state, err
	}
	if got != want {
		return state, ErrObjectDigest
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
