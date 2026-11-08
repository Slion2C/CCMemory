package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/runnerengine"
)

// runBaselineCommand is the in-process equivalent of the CLI command: parse
// resolves a Config, and Run executes it with captured output.
func runBaselineCommand(t *testing.T, cfg Config) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cfg.Output = &out
	err := Run(context.Background(), cfg)
	return out.String(), err
}

// writeDummyBaselineTask puts one unreadable task file in the private baseline
// directory. Detailed task-content behaviour is covered by the runnerengine
// offline API tests; here it only proves app.Run dispatch and lock ownership.
func writeDummyBaselineTask(t *testing.T, dataDir, name string) string {
	t.Helper()
	dir := filepath.Join(dataDir, "runner", "live", "baseline")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunBaselineTasksListsEmptyDirectoryAndReleasesLock(t *testing.T) {
	dir := t.TempDir()
	out, err := runBaselineCommand(t, Config{
		Kind:          BaselineTasks,
		DataDir:       dir,
		BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty list output = %q, want []", out)
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatalf("command did not release the data-directory lock: %v", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunBaselineTasksListIsSafeForUnreadableTask(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeDummyBaselineTask(t, dir, strings.Repeat("a", 64)+".task.json")
	out, err := runBaselineCommand(t, Config{
		Kind:          BaselineTasks,
		DataDir:       dir,
		BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
	})
	if err != nil {
		t.Fatal(err)
	}
	var views []runnerengine.BaselineTaskView
	if err := json.Unmarshal([]byte(out), &views); err != nil {
		t.Fatalf("list output is not JSON: %v\n%s", err, out)
	}
	if len(views) != 1 || views[0].Valid {
		t.Fatalf("views = %+v, want one invalid task", views)
	}
	// The projection is safe: no data directory, task body or raw path.
	for _, forbidden := range []string{dir, `"version"`} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("list output leaked %q: %s", forbidden, out)
		}
	}
}

func TestRunBaselineTasksDiscardRequiresExactExpectations(t *testing.T) {
	dir := t.TempDir()
	for _, req := range []BaselineAdminRequest{
		{Action: BaselineAdminDiscard},
		{Action: BaselineAdminDiscard, LineageID: "lineage"},
		{Action: BaselineAdminDiscard, LineageID: "lineage", ExpectedCheckpointID: "cp"},
		{Action: BaselineAdminDiscard, LineageID: "lineage", ExpectedCheckpointID: "cp", ExpectedLedgerFingerprint: "not-a-hash", ExpectedTaskSHA256: strings.Repeat("a", 64)},
	} {
		out, err := runBaselineCommand(t, Config{Kind: BaselineTasks, DataDir: dir, BaselineAdmin: &req})
		if err == nil {
			t.Fatalf("incomplete request %+v was accepted", req)
		}
		if out != "" {
			t.Fatalf("a failed discard wrote output: %q", out)
		}
	}
}

func TestRunBaselineTasksDoesNotCreateMissingDataDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-data-dir")
	out, err := runBaselineCommand(t, Config{
		Kind:          BaselineTasks,
		DataDir:       missing,
		BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
	})
	if err == nil {
		t.Fatal("listing a missing data directory must fail")
	}
	if out != "" {
		t.Fatalf("a failed list wrote output: %q", out)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listing created the missing data directory: %v", err)
	}

	out, err = runBaselineCommand(t, Config{
		Kind:    BaselineTasks,
		DataDir: missing,
		BaselineAdmin: &BaselineAdminRequest{
			Action:                    BaselineAdminDiscard,
			LineageID:                 "lineage",
			ExpectedCheckpointID:      "checkpoint",
			ExpectedLedgerFingerprint: baselineAbsentLedger,
			ExpectedTaskSHA256:        strings.Repeat("a", 64),
		},
	})
	if err == nil {
		t.Fatal("discarding in a missing data directory must fail")
	}
	if out != "" {
		t.Fatalf("a failed discard wrote output: %q", out)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discard created the missing data directory: %v", err)
	}
}

func TestRunBaselineTasksOccupiedDataDirChangesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	taskPath := writeDummyBaselineTask(t, dir, strings.Repeat("b", 64)+".task.json")
	raw, err := os.ReadFile(taskPath)
	if err != nil {
		t.Fatal(err)
	}

	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	list := func() error {
		_, err := runBaselineCommand(t, Config{
			Kind: BaselineTasks, DataDir: dir,
			BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
		})
		return err
	}
	if err := list(); err == nil {
		t.Fatal("listing must fail while the data directory is occupied")
	}
	got, err := os.ReadFile(taskPath)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("an occupied data directory must leave the task unchanged")
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := list(); err != nil {
		t.Fatalf("the released data directory must permit the list: %v", err)
	}
}

func TestRunBaselineTasksRunsBeforePortAndEngineChecks(t *testing.T) {
	dir := t.TempDir()
	out, err := runBaselineCommand(t, Config{
		Kind:    BaselineTasks,
		DataDir: dir,
		// Both of these would stop every server mode before Run dispatches it.
		Port:             -1,
		AttachmentPolicy: &agentstate.AttachmentPolicy{AllowedRoots: []string{"relative"}},
		BaselineAdmin:    &BaselineAdminRequest{Action: BaselineAdminList},
	})
	if err != nil {
		t.Fatalf("baseline command did not run before port/engine checks: %v", err)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("list output = %q, want []", out)
	}
}
