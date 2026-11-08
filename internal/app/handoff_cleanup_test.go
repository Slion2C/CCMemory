package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/handoff"
)

func writeCutForTest(t *testing.T, dataDir, handoffID, cutID string) string {
	t.Helper()
	dir := filepath.Join(dataDir, "handoff-cuts", handoffID+"-0")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"handoffId":"` + handoffID + `","cutId":"` + cutID + `"}`)
	if err := os.WriteFile(filepath.Join(dir, "cut.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCleanupHandoffCutsRemovesOnlyTerminalSnapshots(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	records := map[string]handoff.Record{
		"ho-ready":     {ID: "ho-ready", Status: handoff.StatusReady},
		"ho-cancelled": {ID: "ho-cancelled", Status: handoff.StatusCancelled},
		"ho-locked": {
			ID: "ho-locked", Status: handoff.StatusFailed,
			FailureCode: handoff.FailureTargetCreateFailed, TargetCreateProof: handoff.TargetCreateProofUnknown,
		},
		"ho-retry": {
			ID: "ho-retry", Status: handoff.StatusFailed,
			FailureCode: handoff.FailureSummarizeTimeout,
		},
		"ho-summary": {ID: "ho-summary", Status: handoff.StatusSummaryReady},
		"ho-active":  {ID: "ho-active", Status: handoff.StatusSummarizing},
	}
	dirs := map[string]string{}
	for id := range records {
		dirs[id] = writeCutForTest(t, dataDir, id, "cut-"+id)
	}
	missing := writeCutForTest(t, dataDir, "ho-missing", "cut-missing")

	lookup := func(_ context.Context, id string) (handoff.Record, error) {
		record, ok := records[id]
		if !ok {
			return handoff.Record{}, handoff.ErrNotFound
		}
		return record, nil
	}
	if err := cleanupHandoffCuts(ctx, dataDir, lookup); err != nil {
		t.Fatalf("cleanup: %v", err)
	}

	for _, id := range []string{"ho-ready", "ho-cancelled", "ho-locked"} {
		if _, err := os.Stat(dirs[id]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s cut survived: %v", id, err)
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cut for deleted handoff survived: %v", err)
	}
	for _, id := range []string{"ho-retry", "ho-summary", "ho-active"} {
		if _, err := os.Stat(dirs[id]); err != nil {
			t.Fatalf("%s cut removed: %v", id, err)
		}
	}
}

func TestCleanupHandoffCutsIgnoresMissingRoot(t *testing.T) {
	if err := cleanupHandoffCuts(context.Background(), t.TempDir(), func(context.Context, string) (handoff.Record, error) {
		t.Fatal("lookup called without cuts")
		return handoff.Record{}, nil
	}); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}
