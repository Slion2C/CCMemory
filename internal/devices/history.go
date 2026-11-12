package devices

import (
	"context"
	"encoding/json"
	"fmt"

	"agentrepo/internal/sessions"
)

const (
	MaxHistoryBatchMessages = sessions.MaxHistoryBatchMessages
	MaxHistoryMessageBytes  = sessions.MaxHistoryBodyBytes
	MaxHistoryBatchBytes    = sessions.MaxHistoryBodyBytes
	MaxHistoryWarningCount  = sessions.MaxHistoryWarningCount
	MaxHistoryWarningBytes  = sessions.MaxHistoryWarningBytes
)

// WithGeneration serializes execution lifecycle notifications against socket
// replacement/re-pairing. action must not call back into Devices.
func (d *Devices) WithGeneration(id string, generation uint64, action func() error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if generation == 0 || generation != d.generation[id] {
		return ErrDeviceToken
	}
	return action()
}

func ValidateHistoryBatch(batch Presence) error {
	if len(batch.Messages) > MaxHistoryBatchMessages {
		return fmt.Errorf("历史批次消息数超过 %d 条", MaxHistoryBatchMessages)
	}
	total := 0
	for _, message := range batch.Messages {
		payload, err := json.Marshal(message)
		if err != nil {
			return fmt.Errorf("历史消息编码失败：%w", err)
		}
		size := len(payload)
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
	warningBytes := 0
	for _, warning := range batch.Warnings {
		size := len(warning.Kind) + len(warning.Message)
		if size > MaxHistoryWarningBytes || warningBytes > MaxHistoryWarningBytes-size {
			return fmt.Errorf("历史批次警告总长度超过 %d KiB", MaxHistoryWarningBytes>>10)
		}
		warningBytes += size
	}
	return nil
}

func (d *Devices) ApplyHistoryBatchForGeneration(ctx context.Context, id string, generation uint64, batch Presence) (sessions.SyncBoundary, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped || generation == 0 || generation != d.generation[id] {
		return sessions.SyncBoundary{}, 0, ErrDeviceToken
	}
	if _, err := d.store.DeviceRepos(ctx, id); err != nil {
		return sessions.SyncBoundary{}, 0, ErrDeviceToken
	}
	if err := ValidateHistoryBatch(batch); err != nil {
		return sessions.SyncBoundary{}, 0, err
	}
	return d.store.AppendHistoryBatch(ctx, id, batch)
}

func (d *Devices) SyncCursors(ctx context.Context, id string) (map[string]sessions.HistoryCursor, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return nil, ErrDeviceToken
	}
	return d.store.SyncCursors(ctx, id)
}
