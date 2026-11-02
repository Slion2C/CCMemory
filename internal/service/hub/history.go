package hub

import (
	"context"
	"fmt"

	"agentrepo/internal/model"
)

const (
	// Keep these aliases for callers and tests that used the Hub package names;
	// the values themselves are owned by model so both ends of the protocol
	// share exactly the same limits.
	MaxHistoryBatchMessages = model.MaxHistoryBatchMessages
	MaxHistoryMessageBytes  = model.MaxHistoryBodyBytes
	MaxHistoryBatchBytes    = model.MaxHistoryBodyBytes
	MaxHistoryWarningCount  = model.MaxHistoryWarningCount
	MaxHistoryWarningBytes  = model.MaxHistoryWarningBytes
)

// ValidateHistoryBatch enforces the protocol limits before a frame reaches
// SQLite. The runner replaces a line larger than the shared body window with
// the small "超大记录已省略" placeholder and splits batches at the same
// boundary.
func ValidateHistoryBatch(batch model.RunnerFrame) error {
	if len(batch.Messages) > MaxHistoryBatchMessages {
		return fmt.Errorf("历史批次消息数超过 %d 条", MaxHistoryBatchMessages)
	}
	var total int
	for _, message := range batch.Messages {
		size := len(message.Text)
		if size > MaxHistoryMessageBytes {
			return fmt.Errorf("单条历史正文超过 %d KiB", MaxHistoryMessageBytes>>10)
		}
		if total > MaxHistoryBatchBytes-size {
			return fmt.Errorf("历史批次正文超过 %d KiB", MaxHistoryBatchBytes>>10)
		}
		total += size
	}
	if len(batch.Warnings) > MaxHistoryWarningCount {
		return fmt.Errorf("历史批次警告数超过 %d 条", MaxHistoryWarningCount)
	}
	var warningBytes int
	for _, warning := range batch.Warnings {
		size := len(warning.Kind) + len(warning.Message)
		if size > MaxHistoryWarningBytes || warningBytes > MaxHistoryWarningBytes-size {
			return fmt.Errorf("历史批次警告总长度超过 %d KiB", MaxHistoryWarningBytes>>10)
		}
		warningBytes += size
	}
	return nil
}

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
	if err := ValidateHistoryBatch(batch); err != nil {
		return model.SyncBoundary{}, 0, err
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
	if err := ValidateHistoryBatch(batch); err != nil {
		return model.SyncBoundary{}, 0, err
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
