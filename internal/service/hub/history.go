package hub

import (
	"context"

	"agentrepo/internal/model"
)

// ApplyHistoryBatchForGeneration accepts history only from the currently
// paired socket. The persisted session row supplies repo_key; runner claims
// are ignored for authorization and storage.
func (d *Devices) ApplyHistoryBatchForGeneration(ctx context.Context, id string, generation uint64, batch model.RunnerFrame) (model.SyncBoundary, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped || generation == 0 || generation != d.generation[id] {
		return model.SyncBoundary{}, 0, ErrDeviceToken
	}
	if _, err := d.store.DeviceRepos(ctx, id); err != nil {
		return model.SyncBoundary{}, 0, ErrDeviceToken
	}
	return d.store.AppendHistoryBatch(ctx, id, batch)
}

// ApplyHistoryBatch is retained for tests and local callers that do not have
// a socket generation. Production WebSocket handlers always use the guarded
// method above.
func (d *Devices) ApplyHistoryBatch(ctx context.Context, id string, batch model.RunnerFrame) (model.SyncBoundary, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return model.SyncBoundary{}, 0, ErrDeviceToken
	}
	if _, err := d.store.DeviceRepos(ctx, id); err != nil {
		return model.SyncBoundary{}, 0, ErrDeviceToken
	}
	return d.store.AppendHistoryBatch(ctx, id, batch)
}

func (d *Devices) SyncCursors(ctx context.Context, id string) (map[string]model.HistoryCursor, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return nil, ErrDeviceToken
	}
	return d.store.SyncCursors(ctx, id)
}
