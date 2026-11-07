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

func TestRunBaselineTasksListsSafeViewsAndReleasesLock(t *testing.T) {
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	out, err := runBaselineCommand(t, Config{
		Kind:          BaselineTasks,
		DataDir:       f.cfg.DataDir,
		BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
	})
	if err != nil {
		t.Fatal(err)
	}
	var views []BaselineTaskView
	if err := json.Unmarshal([]byte(out), &views); err != nil {
		t.Fatalf("list output is not JSON: %v\n%s", err, out)
	}
	if len(views) != 1 {
		t.Fatalf("views = %+v, want exactly the one task", views)
	}
	view := views[0]
	if !view.Valid || view.LineageID != f.hub.state.ID || view.CheckpointID != task.Checkpoint.ID ||
		view.State != task.State || view.ObjectCount != len(task.Objects) ||
		view.LedgerFingerprint != task.ExpectedLedger || view.TaskSHA256 != taskSHA || view.Published {
		t.Fatalf("listed view = %+v", view)
	}
	// The projection is safe: no data directory, native file or task body.
	for _, forbidden := range []string{f.cfg.DataDir, filepath.Base(f.file), `"put"`, `"nonce"`, `"body"`, `"project"`} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("list output leaked %q: %s", forbidden, out)
		}
	}
	// The command must release the data-directory lock before returning.
	lock, err := datalock.Acquire(f.cfg.DataDir)
	if err != nil {
		t.Fatalf("command did not release the data-directory lock: %v", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(taskPath); err != nil {
		t.Fatalf("listing must not remove the task: %v", err)
	}
}

func TestRunBaselineTasksDiscardIsExactAndLeavesLedger(t *testing.T) {
	f, live, task, _, ledgerBefore := offlineFrozenTaskWithLedger(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	ledgerPath := baselineAdminLedgerPath(live.dir, f.hub.state.ID)

	out, err := runBaselineCommand(t, Config{
		Kind:    BaselineTasks,
		DataDir: f.cfg.DataDir,
		BaselineAdmin: &BaselineAdminRequest{
			Action:                    BaselineAdminDiscard,
			LineageID:                 f.hub.state.ID,
			ExpectedCheckpointID:      task.Checkpoint.ID,
			ExpectedLedgerFingerprint: task.ExpectedLedger,
			ExpectedTaskSHA256:        taskSHA,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var result BaselineDiscardResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("discard output is not JSON: %v\n%s", err, out)
	}
	if !result.Removed || !result.Quarantined || result.AlreadyDiscarded ||
		!result.LedgerUnchanged || !result.HubStateUnchanged ||
		result.LineageID != f.hub.state.ID || result.CheckpointID != task.Checkpoint.ID ||
		result.TaskSHA256 != taskSHA || result.LedgerFingerprint != task.ExpectedLedger {
		t.Fatalf("discard receipt = %+v", result)
	}
	if _, err := os.Stat(taskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discard must remove the live task: %v", err)
	}
	// The quarantine is byte-exact and the audit names the exact action.
	quarantine, auditPath := adminQuarantinePaths(live, taskSHA)
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("quarantined bytes differ from the original task")
	}
	var audit baselineDiscardAudit
	if err := json.Unmarshal(readAdminTestFile(t, auditPath), &audit); err != nil {
		t.Fatal(err)
	}
	if audit.Version != baselineAdminAuditVersion || audit.Operator != baselineAdminOperator ||
		audit.LineageID != f.hub.state.ID || audit.CheckpointID != task.Checkpoint.ID ||
		audit.TaskSHA256 != taskSHA || audit.LedgerFingerprint != task.ExpectedLedger ||
		!audit.LedgerUnchanged || !audit.HubStateUnchanged {
		t.Fatalf("audit = %+v", audit)
	}
	// The ledger is byte-identical; this command never advances or resets it.
	if got := readAdminTestFile(t, ledgerPath); !bytes.Equal(got, ledgerBefore) {
		t.Fatal("discard changed the ledger bytes")
	}
	for _, forbidden := range []string{f.cfg.DataDir, filepath.Base(f.file), `"put"`, `"nonce"`, `"body"`, `"project"`} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("discard output leaked %q: %s", forbidden, out)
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
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	lock, err := datalock.Acquire(f.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	list := func() error {
		_, err := runBaselineCommand(t, Config{
			Kind:          BaselineTasks,
			DataDir:       f.cfg.DataDir,
			BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
		})
		return err
	}
	discard := func() error {
		_, err := runBaselineCommand(t, Config{
			Kind:    BaselineTasks,
			DataDir: f.cfg.DataDir,
			BaselineAdmin: &BaselineAdminRequest{
				Action:                    BaselineAdminDiscard,
				LineageID:                 f.hub.state.ID,
				ExpectedCheckpointID:      task.Checkpoint.ID,
				ExpectedLedgerFingerprint: task.ExpectedLedger,
				ExpectedTaskSHA256:        taskSHA,
			},
		})
		return err
	}
	if err := list(); err == nil {
		t.Fatal("listing must fail while the data directory is occupied")
	}
	if err := discard(); err == nil {
		t.Fatal("discard must fail while the data directory is occupied")
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, raw) {
		t.Fatal("an occupied data directory must leave the task unchanged")
	}
	assertNoAdminAudit(t, live)
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := discard(); err != nil {
		t.Fatalf("the released data directory must permit the discard: %v", err)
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
	if got := strings.TrimSpace(out); got != "[]" {
		t.Fatalf("empty data directory list = %q, want []", got)
	}
	for _, name := range []string{"runner", "hub", "agentrepo.db"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("baseline command created %q: %v", name, err)
		}
	}
}

func TestRunBaselineTasksRejectsInvalidRequestBeforeDirectoryWork(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("a", 64)
	discard := func(mutate func(*BaselineAdminRequest)) *BaselineAdminRequest {
		req := &BaselineAdminRequest{
			Action:                    BaselineAdminDiscard,
			LineageID:                 "lineage",
			ExpectedCheckpointID:      "checkpoint",
			ExpectedLedgerFingerprint: baselineAbsentLedger,
			ExpectedTaskSHA256:        sha,
		}
		if mutate != nil {
			mutate(req)
		}
		return req
	}
	cases := []struct {
		name string
		req  *BaselineAdminRequest
	}{
		{"missing request", nil},
		{"unknown action", &BaselineAdminRequest{Action: "prune"}},
		{"list with expected values", &BaselineAdminRequest{Action: BaselineAdminList, LineageID: "lineage"}},
		{"discard without lineage", discard(func(r *BaselineAdminRequest) { r.LineageID = "" })},
		{"discard without checkpoint", discard(func(r *BaselineAdminRequest) { r.ExpectedCheckpointID = "" })},
		{"discard without ledger", discard(func(r *BaselineAdminRequest) { r.ExpectedLedgerFingerprint = "" })},
		{"discard without task sha", discard(func(r *BaselineAdminRequest) { r.ExpectedTaskSHA256 = "" })},
		{"discard with invalid task sha", discard(func(r *BaselineAdminRequest) { r.ExpectedTaskSHA256 = "not-a-digest" })},
		{"discard with invalid ledger", discard(func(r *BaselineAdminRequest) { r.ExpectedLedgerFingerprint = "not-a-digest" })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runBaselineCommand(t, Config{
				Kind:          BaselineTasks,
				DataDir:       dir,
				BaselineAdmin: tc.req,
			})
			if err == nil {
				t.Fatalf("%s: request accepted", tc.name)
			}
			if out != "" {
				t.Fatalf("%s: invalid request wrote output: %q", tc.name, out)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("%s: invalid request touched the data directory: %v", tc.name, entries)
			}
		})
	}
}

func TestRunBaselineTasksPropagatesContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	var out bytes.Buffer
	err := Run(ctx, Config{
		Kind:          BaselineTasks,
		DataDir:       dir,
		BaselineAdmin: &BaselineAdminRequest{Action: BaselineAdminList},
		Output:        &out,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("list with a cancelled context: %v, want context.Canceled", err)
	}
	if out.Len() != 0 {
		t.Fatalf("cancelled list wrote output: %q", out.String())
	}

	missing := filepath.Join(t.TempDir(), "missing-data-dir")
	err = Run(ctx, Config{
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
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("discard with a cancelled context: %v, want context.Canceled", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled discard created the missing data directory: %v", err)
	}
}
