package handoffadapter_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
)

func TestCutStoreWritesAndFindsByCutID(t *testing.T) {
	dataDir := t.TempDir()
	store := handoffadapter.CutStore{DataDir: dataDir}
	dir := store.Dir("ho-1", 2)
	if want := filepath.Join(dataDir, "handoff-cuts", "ho-1-2"); dir != want {
		t.Fatalf("dir = %q, want %q", dir, want)
	}
	cut := handoffadapter.Cut{
		HandoffID: "ho-1", CutID: "cut-1", SourceHead: "head",
		SourceAgent: "claude", NativeSessionID: "session-1",
	}
	if err := store.Write(dir, cut); err != nil {
		t.Fatal(err)
	}
	found, err := store.Find("ho-1", "cut-1")
	if err != nil {
		t.Fatal(err)
	}
	if found.Dir != dir || found.SourceAgent != "claude" || found.NativeSessionID != "session-1" {
		t.Fatalf("found = %+v", found)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cut.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["Dir"]; ok {
		t.Fatalf("cut.json leaked Dir: %s", raw)
	}
	if fields["handoffId"] != "ho-1" || fields["cutId"] != "cut-1" {
		t.Fatalf("cut.json keys changed: %s", raw)
	}
	if _, err := store.Find("ho-1", "other"); err == nil {
		t.Fatal("missing cut found")
	}
}

func TestCutStoreCleanupKeepsLiveAndRetryableCuts(t *testing.T) {
	dataDir := t.TempDir()
	store := handoffadapter.CutStore{DataDir: dataDir}
	mustCut := func(id, cutID string) string {
		dir := store.Dir(id, 1)
		if err := store.Write(dir, handoffadapter.Cut{HandoffID: id, CutID: cutID}); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	activeDir := mustCut("ho-active", "c1")
	readyDir := mustCut("ho-ready", "c2")
	lockedDir := mustCut("ho-locked", "c3")
	retryableDir := mustCut("ho-retry", "c4")
	staging := filepath.Join(dataDir, "handoff-cuts", ".cut-crash")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}

	records := map[string]handoff.Record{
		"ho-active": {ID: "ho-active", Status: handoff.StatusSummarizing},
		"ho-ready":  {ID: "ho-ready", Status: handoff.StatusReady},
		"ho-locked": {
			ID: "ho-locked", Status: handoff.StatusFailed,
			FailureCode:       handoff.FailureTargetCreateFailed,
			TargetCreateProof: handoff.TargetCreateProofUnknown,
		},
		"ho-retry": {
			ID: "ho-retry", Status: handoff.StatusFailed,
			FailureCode: handoff.FailureSummarizeTimeout,
		},
	}
	lookup := func(_ context.Context, id string) (handoff.Record, error) {
		record, ok := records[id]
		if !ok {
			return handoff.Record{}, handoff.ErrNotFound
		}
		return record, nil
	}
	if err := store.Cleanup(context.Background(), lookup); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{activeDir, retryableDir} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("kept cut missing %s: %v", dir, err)
		}
	}
	for _, dir := range []string{readyDir, lockedDir, staging} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("terminal cut still present %s: %v", dir, err)
		}
	}
}
