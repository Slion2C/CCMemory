package runnerengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// offlineRefusedTask builds a real refused task through the worker. The fake Hub
// refuses the content, so the task carries its frozen put and stays held.
func offlineRefusedTask(t *testing.T) (persistFixture, *LiveSync, baselineTask) {
	t.Helper()
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub, refuse: lineage.ErrConflict}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineRefused) {
		t.Fatalf("create refused task: %v", err)
	}
	task := mustBaselineTask(t, live, f)
	if task.State != baselineRefused {
		t.Fatalf("task state %q, want refused", task.State)
	}
	return f, live, task
}

// offlineFrozenTaskWithLedger creates a held frozen task while a ledger already
// exists, so discard must prove that ledger is byte-identical afterwards.
func offlineFrozenTaskWithLedger(t *testing.T) (persistFixture, *LiveSync, baselineTask, livesync.Ledger, []byte) {
	t.Helper()
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: failKind(agentstate.KindManifest, errBaselineNetwork)}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	ledger := livesync.Ledger{
		SourceKey: f.hub.state.ID,
		Baseline: livesync.Baseline{
			CheckpointID: "checkpoint-preexisting", ManifestSHA256: strings.Repeat("a", 64),
		},
		Offset: 1, PrefixSHA256: strings.Repeat("b", 64), Hasher: []byte("hasher-state"),
	}
	if err := (livesync.LedgerStore{Dir: live.dir}).Save(f.hub.state.ID, ledger); err != nil {
		t.Fatal(err)
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineNetwork) {
		t.Fatalf("freeze with ledger: %v", err)
	}
	task := mustBaselineTask(t, live, f)
	if task.State != baselineFrozen {
		t.Fatalf("task state %q, want frozen", task.State)
	}
	want, err := ledgerDigest(ledger)
	if err != nil || task.ExpectedLedger != want {
		t.Fatalf("task expected ledger %q, want %q (err=%v)", task.ExpectedLedger, want, err)
	}
	path := baselineAdminLedgerPath(live.dir, f.hub.state.ID)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved ledger: %v", err)
	}
	return f, live, task, ledger, before
}

func readAdminTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func adminTaskPath(live *LiveSync, lineageID string) string {
	return live.baselineTaskPath(lineageID)
}

func adminQuarantinePaths(live *LiveSync, taskSHA string) (string, string) {
	dir := filepath.Join(live.dir, "baseline", "discarded")
	return filepath.Join(dir, taskSHA+".task.json"), filepath.Join(dir, taskSHA+".audit.json")
}

func assertNoAdminAudit(t *testing.T, live *LiveSync) {
	t.Helper()
	dir := filepath.Join(live.dir, "baseline", "discarded")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unexpected quarantine entries: %v", entries)
	}
}

func TestOfflineBaselineTasksListsSafeFieldsAndCorruptEntries(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	taskRaw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(taskRaw)

	// Two corrupt files. The first hides a path-like lineage ID; the listing must
	// never echo it. The second is malformed JSON.
	secret := `C:\secret-native\private-session.jsonl`
	unknownName := baselineAdminTaskName("tampered-lineage")
	unknownRaw := []byte(`{"version":99,"lineageId":"` + strings.ReplaceAll(secret, `\`, `\\`) + `"}`)
	if err := os.WriteFile(filepath.Join(live.dir, "baseline", unknownName), unknownRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	invalidName := baselineAdminTaskName("invalid-json-lineage")
	if err := os.WriteFile(filepath.Join(live.dir, "baseline", invalidName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A non-hash file name is not echoed as a TaskID, even in an error entry.
	if err := os.WriteFile(filepath.Join(live.dir, "baseline", "operator-note.task.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Listing must not need or create an object store.
	objectDir := filepath.Join(f.cfg.DataDir, "runner", "checkpoint-objects")
	if err := os.RemoveAll(objectDir); err != nil {
		t.Fatal(err)
	}

	views, err := OfflineBaselineTasks(ctx, f.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(objectDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listing created the object store: %v", err)
	}
	var valid, unknown, invalid, unnamed *BaselineTaskView
	for i := range views {
		switch views[i].TaskID {
		case strings.TrimSuffix(filepath.Base(taskPath), ".task.json"):
			valid = &views[i]
		case strings.TrimSuffix(unknownName, ".task.json"):
			unknown = &views[i]
		case strings.TrimSuffix(invalidName, ".task.json"):
			invalid = &views[i]
		case "":
			unnamed = &views[i]
		}
	}
	if valid == nil || !valid.Valid || valid.LineageID != f.hub.state.ID || valid.State != baselineRefused ||
		valid.CheckpointID != task.Checkpoint.ID || valid.ObjectCount != len(task.Objects) ||
		valid.LedgerFingerprint != task.ExpectedLedger || valid.TaskSHA256 != taskSHA || valid.Published {
		t.Fatalf("valid view = %+v", valid)
	}
	if unknown == nil || unknown.Valid || unknown.Error != baselineAdminErrorVersion || unknown.LineageID != "" ||
		unknown.TaskSHA256 != sha256Hex(unknownRaw) {
		t.Fatalf("unknown-version view = %+v", unknown)
	}
	if invalid == nil || invalid.Valid || invalid.Error != baselineAdminErrorJSON || invalid.LineageID != "" {
		t.Fatalf("invalid-json view = %+v", invalid)
	}
	if unnamed == nil || unnamed.Valid || unnamed.TaskID != "" || unnamed.Error != baselineAdminErrorVersion {
		t.Fatalf("non-hash task name must not be echoed: %+v", unnamed)
	}
	encoded, err := json.Marshal(views)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{secret, "secret-native", filepath.Base(f.item.File), `"put"`, `"nonce"`, `"body"`, `"project"`} {
		if bytes.Contains(encoded, []byte(forbidden)) {
			t.Fatalf("listing leaked %q: %s", forbidden, encoded)
		}
	}
}

func TestOfflineDiscardRefusedQuarantinesExactBytesAndLeavesLedgerAndCAS(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	objectDir := filepath.Join(f.cfg.DataDir, "runner", "checkpoint-objects")
	if err := os.MkdirAll(objectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(objectDir, "cas-sentinel")
	if err := os.WriteFile(sentinel, []byte("CAS-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Quarantined || !result.Removed || result.AlreadyDiscarded ||
		!result.LedgerUnchanged || !result.HubStateUnchanged ||
		result.PublishedCheckpointRetained || result.PublishedCheckpointUnknown || result.PublishedCheckpointID != "" {
		t.Fatalf("refused result = %+v", result)
	}
	if _, err := os.Stat(taskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("live task must be removed: %v", err)
	}
	quarantine, auditPath := adminQuarantinePaths(live, taskSHA)
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("quarantined task bytes differ from the original")
	}
	auditRaw := readAdminTestFile(t, auditPath)
	var audit baselineDiscardAudit
	if err := json.Unmarshal(auditRaw, &audit); err != nil {
		t.Fatal(err)
	}
	if audit.Version != baselineAdminAuditVersion || audit.Operator != baselineAdminOperator || audit.At.IsZero() ||
		audit.At.Location() != time.UTC || audit.LineageID != f.hub.state.ID ||
		audit.CheckpointID != task.Checkpoint.ID || audit.TaskSHA256 != taskSHA ||
		audit.LedgerFingerprint != task.ExpectedLedger || audit.TaskFile != taskSHA+".task.json" ||
		!audit.LedgerUnchanged || !audit.HubStateUnchanged || audit.Published {
		t.Fatalf("audit = %+v", audit)
	}
	for _, forbidden := range []string{filepath.Base(f.item.File), `"put"`, `"nonce"`, `"body"`, `"project"`} {
		if bytes.Contains(auditRaw, []byte(forbidden)) {
			t.Fatalf("audit leaked %q: %s", forbidden, auditRaw)
		}
	}
	if _, ok, err := (livesync.LedgerStore{Dir: live.dir}).Load(f.hub.state.ID); err != nil || ok {
		t.Fatalf("refused discard must not create a ledger: ok=%v err=%v", ok, err)
	}
	if got := readAdminTestFile(t, sentinel); !bytes.Equal(got, []byte("CAS-BYTES")) {
		t.Fatal("discard touched the object store")
	}

	// The same action is an idempotent receipt. It verifies the existing audit
	// instead of writing a second or different one.
	repeat, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA)
	if err != nil {
		t.Fatalf("repeat discard: %v", err)
	}
	if !repeat.AlreadyDiscarded || !repeat.Quarantined || !repeat.Removed || !repeat.LedgerUnchanged {
		t.Fatalf("repeat result = %+v", repeat)
	}
	entries, err := os.ReadDir(filepath.Join(live.dir, "baseline", "discarded"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("repeat must keep exactly the task and audit files, got %v", entries)
	}
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("repeat discard corrupted the quarantine")
	}
	if got := readAdminTestFile(t, auditPath); !bytes.Equal(got, auditRaw) {
		t.Fatal("repeat discard rewrote the audit")
	}
}

func TestOfflineDiscardFrozenLeavesLedgerByteIdentical(t *testing.T) {
	ctx := context.Background()
	f, live, task, ledger, ledgerBefore := offlineFrozenTaskWithLedger(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	ledgerPath := baselineAdminLedgerPath(live.dir, f.hub.state.ID)
	wantFingerprint, err := ledgerDigest(ledger)
	if err != nil {
		t.Fatal(err)
	}

	result, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Removed || !result.Quarantined || result.LedgerFingerprint != wantFingerprint ||
		!result.LedgerUnchanged || !result.HubStateUnchanged || result.PublishedCheckpointRetained {
		t.Fatalf("frozen result = %+v", result)
	}
	if got := readAdminTestFile(t, ledgerPath); !bytes.Equal(got, ledgerBefore) {
		t.Fatal("frozen discard changed the ledger bytes")
	}
	current, err := baselineAdminLedgerFingerprint(ctx, live.dir, f.hub.state.ID)
	if err != nil || current != task.ExpectedLedger {
		t.Fatalf("ledger fingerprint %q, want %q (err=%v)", current, task.ExpectedLedger, err)
	}
	quarantine, _ := adminQuarantinePaths(live, taskSHA)
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("frozen quarantine bytes differ from the original")
	}
	if _, err := os.Stat(taskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("frozen task must be removed: %v", err)
	}
}

func TestOfflineDiscardConfirmedReportsPublishedFactsAndLeavesLedger(t *testing.T) {
	ctx := context.Background()
	f, _, live := baselineBaseTask(t, baseConfirmed)
	task := mustBaselineTask(t, live, f)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	result, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !result.PublishedCheckpointRetained || result.PublishedCheckpointID == "" ||
		result.PublishedCheckpointUnknown || !result.LedgerUnchanged || !result.HubStateUnchanged ||
		!result.Removed || !result.Quarantined {
		t.Fatalf("confirmed result = %+v", result)
	}
	if _, ok, err := (livesync.LedgerStore{Dir: live.dir}).Load(f.hub.state.ID); err != nil || ok {
		t.Fatalf("confirmed discard must leave the absent ledger absent: ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(taskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed task must be removed: %v", err)
	}
	quarantine, _ := adminQuarantinePaths(live, taskSHA)
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("confirmed quarantine bytes differ from the original")
	}
}

func TestOfflineDiscardPutFrozenReportsUnknownPublishedCheckpoint(t *testing.T) {
	ctx := context.Background()
	f, _, live := baselineBaseTask(t, basePut)
	task := mustBaselineTask(t, live, f)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	result, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !result.PublishedCheckpointUnknown || result.PublishedCheckpointRetained ||
		result.PublishedCheckpointID != "" || !result.LedgerUnchanged || !result.HubStateUnchanged ||
		!result.Removed || !result.Quarantined {
		t.Fatalf("put-frozen result = %+v", result)
	}
	if _, ok, err := (livesync.LedgerStore{Dir: live.dir}).Load(f.hub.state.ID); err != nil || ok {
		t.Fatalf("put-frozen discard must not create a ledger: ok=%v err=%v", ok, err)
	}
	quarantine, _ := adminQuarantinePaths(live, taskSHA)
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("put-frozen quarantine bytes differ from the original")
	}
}

func TestOfflineDiscardRejectsMismatchedExpectations(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	wrongSHA := sha256Hex([]byte("a different task body"))

	cases := []struct {
		name       string
		checkpoint string
		ledger     string
		sha        string
	}{
		{"checkpoint", "checkpoint-other", task.ExpectedLedger, taskSHA},
		{"ledger", task.Checkpoint.ID, "fingerprint-other", taskSHA},
		{"task-sha", task.Checkpoint.ID, task.ExpectedLedger, wrongSHA},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, c.checkpoint, c.ledger, c.sha)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("mismatch %s: %v, want ErrConflict", c.name, err)
			}
			if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, raw) {
				t.Fatal("a mismatch must not rewrite the task")
			}
			assertNoAdminAudit(t, live)
		})
	}

	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); err != nil {
		t.Fatalf("the unchanged task must still discard: %v", err)
	}
}

func TestOfflineDiscardRefusesCorruptTasks(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	original := readAdminTestFile(t, taskPath)

	// Malformed JSON: pass the tampered bytes' own SHA so the checksum guard is
	// satisfied and the JSON guard is the one under test.
	tampered := []byte("{not json")
	if err := os.WriteFile(taskPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, sha256Hex(tampered)); !errors.Is(err, ErrBaselineTaskCorrupt) {
		t.Fatalf("malformed JSON: %v, want ErrBaselineTaskCorrupt", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, tampered) {
		t.Fatal("a corrupt task must not be rewritten")
	}
	assertNoAdminAudit(t, live)

	// Unknown version is not blindly deleted either.
	unknown := []byte(`{"version":99,"lineageId":"` + f.hub.state.ID + `"}`)
	if err := os.WriteFile(taskPath, unknown, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, sha256Hex(unknown)); !errors.Is(err, ErrBaselineTaskCorrupt) {
		t.Fatalf("unknown version: %v, want ErrBaselineTaskCorrupt", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, unknown) {
		t.Fatal("an unknown-version task must not be rewritten")
	}
	assertNoAdminAudit(t, live)

	// A task whose saved identity does not match its hashed filename is invalid.
	mismatched := bytes.Replace(original, []byte(`"lineageId":"`+f.hub.state.ID+`"`), []byte(`"lineageId":"other-lineage"`), 1)
	if bytes.Equal(mismatched, original) {
		t.Fatal("fixture did not contain the expected lineage field")
	}
	if err := os.WriteFile(taskPath, mismatched, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, sha256Hex(mismatched)); !errors.Is(err, ErrBaselineTaskCorrupt) {
		t.Fatalf("identity mismatch: %v, want ErrBaselineTaskCorrupt", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, mismatched) {
		t.Fatal("an identity-mismatched task must not be rewritten")
	}
	assertNoAdminAudit(t, live)
}

func TestOfflineDiscardRefusesSymlinkLeaf(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	original := readAdminTestFile(t, taskPath)
	target := filepath.Join(t.TempDir(), "linked-task.json")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(taskPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, taskPath); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, sha256Hex(original)); !errors.Is(err, ErrBaselineTaskUnsafe) {
		t.Fatalf("symlink leaf: %v, want ErrBaselineTaskUnsafe", err)
	}
	if _, err := os.Lstat(taskPath); err != nil {
		t.Fatalf("symlink task must remain: %v", err)
	}
	if got := readAdminTestFile(t, target); !bytes.Equal(got, original) {
		t.Fatal("symlink target must remain untouched")
	}
	assertNoAdminAudit(t, live)
}

func TestOfflineDiscardRefusesNonRegularLeaf(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	original := readAdminTestFile(t, taskPath)
	if err := os.Remove(taskPath); err != nil {
		t.Fatal(err)
	}
	// A directory is not a symlink, so this exercises the non-regular leaf guard
	// even on hosts without symlink privilege.
	if err := os.Mkdir(taskPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, sha256Hex(original)); !errors.Is(err, ErrBaselineTaskUnsafe) {
		t.Fatalf("non-regular leaf: %v, want ErrBaselineTaskUnsafe", err)
	}
	if info, err := os.Lstat(taskPath); err != nil || !info.IsDir() {
		t.Fatalf("non-regular task path must remain a directory: info=%v err=%v", info, err)
	}
	assertNoAdminAudit(t, live)
}

func TestOfflineBaselineAdminRefusesOccupiedDataDir(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	lock, err := datalock.Acquire(f.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineBaselineTasks(ctx, f.cfg.DataDir); err == nil {
		t.Fatal("listing must fail while the data directory is occupied")
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); err == nil {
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

	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); err != nil {
		t.Fatalf("the released directory must permit the discard: %v", err)
	}
}

func TestOfflineBaselineAdminDoesNotCreateMissingDataDir(t *testing.T) {
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "missing-data-dir")
	if _, err := OfflineBaselineTasks(ctx, missing); err == nil {
		t.Fatal("listing a missing data directory must fail")
	}
	if _, err := OfflineDiscardBaselineTask(ctx, missing, "lineage", "checkpoint", baselineAbsentLedger, strings.Repeat("a", 64)); err == nil {
		t.Fatal("discarding in a missing data directory must fail")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the admin API created a missing data directory: %v", err)
	}
}

func TestOfflineDiscardFaultedAuditLeavesOriginalAndRetryIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	quarantine, auditPath := adminQuarantinePaths(live, taskSHA)

	injected := errors.New("injected audit writer failure")
	if _, err := offlineDiscardBaselineTaskHooks(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA,
		baselineDiscardHooks{write: func(context.Context, string, []byte) error { return injected }}); !errors.Is(err, injected) {
		t.Fatalf("faulted task-bytes write: %v", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, raw) {
		t.Fatal("a failed task-bytes audit must leave the original task")
	}
	if _, err := os.Stat(quarantine); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no quarantine should exist: %v", err)
	}

	// Fail the second write: the exact task bytes are durable, but the metadata is
	// not, so the original task must still remain.
	calls := 0
	if _, err := offlineDiscardBaselineTaskHooks(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA,
		baselineDiscardHooks{write: func(ctx context.Context, path string, data []byte) error {
			calls++
			if calls == 2 {
				return injected
			}
			return writeBaselineQuarantineExclusive(ctx, path, data)
		}}); !errors.Is(err, injected) {
		t.Fatalf("faulted audit-metadata write: %v", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, raw) {
		t.Fatal("a failed metadata audit must leave the original task")
	}
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("the partial quarantine must contain the exact task bytes")
	}
	if _, err := os.Stat(auditPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the audit metadata must be absent: %v", err)
	}

	// Retrying the same action completes without overwriting the quarantine.
	result, err := offlineDiscardBaselineTaskHooks(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA, baselineDiscardHooks{})
	if err != nil {
		t.Fatalf("retry after a faulted audit: %v", err)
	}
	if !result.Removed || !result.Quarantined || result.AlreadyDiscarded {
		t.Fatalf("retry result = %+v", result)
	}
	if _, err := os.Stat(taskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry must remove the original task: %v", err)
	}
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("retry corrupted the quarantined task bytes")
	}
	auditRaw := readAdminTestFile(t, auditPath)
	var audit baselineDiscardAudit
	if err := json.Unmarshal(auditRaw, &audit); err != nil || audit.TaskSHA256 != taskSHA || audit.At.IsZero() {
		t.Fatalf("retry audit = %+v err=%v", audit, err)
	}
	entries, err := os.ReadDir(filepath.Join(live.dir, "baseline", "discarded"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("retry must keep exactly two audit files, got %v", entries)
	}
}

func TestOfflineDiscardRechecksTaskSHAUnderLock(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	quarantine, auditPath := adminQuarantinePaths(live, taskSHA)
	modified := append(append([]byte(nil), raw...), ' ')

	result, err := offlineDiscardBaselineTaskHooks(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA,
		baselineDiscardHooks{afterAudit: func(context.Context) error {
			return os.WriteFile(taskPath, modified, 0o600)
		}})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("external modification: %v, want ErrConflict", err)
	}
	if !result.Quarantined || result.Removed {
		t.Fatalf("conflicted result = %+v", result)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, modified) {
		t.Fatal("the externally modified task must remain")
	}
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("the quarantine must keep the exact original bytes")
	}
	if _, err := os.Stat(auditPath); err != nil {
		t.Fatalf("the audit metadata must remain: %v", err)
	}

	// Restoring the exact original bytes makes the same action complete against
	// the existing, semantically identical audit.
	if err := os.WriteFile(taskPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := offlineDiscardBaselineTaskHooks(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA, baselineDiscardHooks{})
	if err != nil {
		t.Fatalf("retry after restoring the original: %v", err)
	}
	if !again.Removed || again.AlreadyDiscarded {
		t.Fatalf("restored retry result = %+v", again)
	}
	if got := readAdminTestFile(t, quarantine); !bytes.Equal(got, raw) {
		t.Fatal("retry must not rewrite the quarantine")
	}
}

func TestOfflineDiscardReceiptRejectsTamperedAudit(t *testing.T) {
	ctx := context.Background()
	f, live, task := offlineRefusedTask(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); err != nil {
		t.Fatal(err)
	}
	_, auditPath := adminQuarantinePaths(live, taskSHA)
	var audit baselineDiscardAudit
	if err := json.Unmarshal(readAdminTestFile(t, auditPath), &audit); err != nil {
		t.Fatal(err)
	}
	// A tampered audit must not turn into a successful receipt, even though the
	// quarantined task itself is still exact.
	audit.State = baselineConfirmed
	changed, err := json.Marshal(audit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auditPath, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); !errors.Is(err, ErrConflict) {
		t.Fatalf("tampered audit: %v, want ErrConflict", err)
	}
}

func TestOfflineDiscardRejectsCorruptLedger(t *testing.T) {
	ctx := context.Background()
	f, live, task, _, _ := offlineFrozenTaskWithLedger(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)
	if err := os.WriteFile(baselineAdminLedgerPath(live.dir, f.hub.state.ID), []byte("{not a ledger"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); !errors.Is(err, ErrConflict) {
		t.Fatalf("corrupt ledger: %v, want ErrConflict", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, raw) {
		t.Fatal("a corrupt ledger must leave the task unchanged")
	}
	assertNoAdminAudit(t, live)
}

func TestOfflineDiscardRejectsLedgerChangedAfterListing(t *testing.T) {
	ctx := context.Background()
	f, live, task, _, _ := offlineFrozenTaskWithLedger(t)
	taskPath := adminTaskPath(live, f.hub.state.ID)
	raw := readAdminTestFile(t, taskPath)
	taskSHA := sha256Hex(raw)

	// An unrelated ledger write after the operator listed the task is a conflict,
	// not a reason to overwrite or remove it.
	unrelated := livesync.Ledger{
		SourceKey: f.hub.state.ID,
		Baseline:  livesync.Baseline{CheckpointID: "checkpoint-unrelated", ManifestSHA256: strings.Repeat("f", 64)},
		Offset:    2, PrefixSHA256: strings.Repeat("c", 64), Hasher: []byte("other"),
	}
	if err := (livesync.LedgerStore{Dir: live.dir}).Save(f.hub.state.ID, unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := OfflineDiscardBaselineTask(ctx, f.cfg.DataDir, f.hub.state.ID, task.Checkpoint.ID, task.ExpectedLedger, taskSHA); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed ledger: %v, want ErrConflict", err)
	}
	if got := readAdminTestFile(t, taskPath); !bytes.Equal(got, raw) {
		t.Fatal("a changed ledger must leave the task unchanged")
	}
	assertNoAdminAudit(t, live)
}
