package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/handoff"
)

// cleanupHandoffCuts removes local native snapshots whose handoff reached a
// terminal state. A retryable failure keeps its cut because the retry reuses
// the same source cut; summary_ready never expires and always keeps it.
// Records that vanished (for example a deleted lineage) are terminal too. The
// lookup is supplied by the runner so this function stays testable.
func cleanupHandoffCuts(ctx context.Context, dataDir string, lookup func(context.Context, string) (handoff.Record, error)) error {
	root := filepath.Join(dataDir, "handoff-cuts")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法读取本地交接切点：%w", err)
	}
	type state struct {
		terminal bool
		known    bool
	}
	states := map[string]state{}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		dir := filepath.Join(root, name)
		if strings.HasPrefix(name, ".cut-") {
			// A crash can leave an unrenamed temporary snapshot. It never
			// belongs to a handoff record.
			if err := os.RemoveAll(dir); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "cut.json"))
		if err != nil {
			continue
		}
		var cut struct {
			HandoffID string `json:"handoffId"`
		}
		if json.Unmarshal(raw, &cut) != nil || cut.HandoffID == "" {
			continue
		}
		cached, ok := states[cut.HandoffID]
		if !ok {
			cached.terminal, cached.known = cutIsTerminal(ctx, cut.HandoffID, lookup)
			states[cut.HandoffID] = cached
		}
		if !cached.known || !cached.terminal {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cutIsTerminal reports whether a handoff no longer needs its local cut. A
// lookup error other than not-found is transient: keep the cut and try again on
// the next poll.
func cutIsTerminal(ctx context.Context, id string, lookup func(context.Context, string) (handoff.Record, error)) (bool, bool) {
	record, err := lookup(ctx, id)
	if errors.Is(err, handoff.ErrNotFound) {
		return true, true
	}
	if err != nil {
		return false, false
	}
	switch record.Status {
	case handoff.StatusReady, handoff.StatusCancelled:
		return true, true
	case handoff.StatusFailed:
		_, _, planErr := handoff.RetryPlan(record)
		return errors.Is(planErr, handoff.ErrNotRetryable), true
	default:
		return false, true
	}
}
