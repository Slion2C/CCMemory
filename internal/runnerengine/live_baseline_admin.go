package runnerengine

// Offline baseline task administration. This is the safe operator surface for a
// held or refused automatic baseline task, which otherwise blocks its lineage
// forever.
//
// The functions here are intentionally not wired to a CLI, mode, worker or
// transport in this file. A caller invokes them while no Runner or Hub owns the
// data directory. Each function acquires the data-directory lock for its whole
// action, and an already occupied directory is an error. Nothing is sent to the
// Hub, no process is stopped, and no lease or runtime is changed.
//
// Discarding is not a rollback. It never removes a checkpoint the Hub already
// stores, never advances or resets the local ledger, never drops code evidence,
// never deletes a CAS object and never releases execution ownership. It only
// preserves the exact task bytes in a private quarantine audit and then removes
// the task file. A confirmed task may already have a stored Hub checkpoint; the
// result records that those published facts remain and that the ledger is
// unchanged.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

const (
	// baselineAdminAuditVersion versions the private quarantine metadata. The
	// quarantined task itself is kept byte for byte, not re-encoded.
	baselineAdminAuditVersion = 1
	// baselineAdminOperator is the fixed audit principal. This API is local and
	// offline; it has no credential or caller identity to record.
	baselineAdminOperator = "agentrepo/offline-baseline-discard"
	// maxBaselineAdminTaskBytes is the same 16 MiB admission limit used for other
	// private checkpoint metadata. It is checked before any result buffer grows.
	maxBaselineAdminTaskBytes = maxCheckpointMetadataBytes
	// baselineAdminAuditNote is stable, safe audit text. It deliberately contains
	// no native path, request body or process detail.
	baselineAdminAuditNote = "offline discard; no Hub checkpoint rollback, no ledger advance, no CAS deletion"
)

// Fixed error codes reported by OfflineBaselineTasks for entries that cannot be
// administered. They are stable and contain no raw path or task content, so a
// corrupt file can be reported without exposing secrets. There is deliberately
// no API to clean up a corrupt task yet.
const (
	baselineAdminErrorUnreadable = "task-unreadable"
	baselineAdminErrorNotRegular = "task-not-regular"
	baselineAdminErrorTooLarge   = "task-too-large"
	baselineAdminErrorMissing    = "task-missing"
	baselineAdminErrorChanged    = "task-changed"
	baselineAdminErrorJSON       = "task-json-invalid"
	baselineAdminErrorVersion    = "task-version-unknown"
	baselineAdminErrorMismatch   = "task-file-mismatch"
	baselineAdminErrorInvalid    = "task-invalid"
	baselineAdminErrorPath       = "task-path-unsafe"
)

var (
	// ErrConflict means the task or the local ledger no longer matches the values
	// the operator observed. Nothing is changed and the caller should list again.
	// It is distinct from lineage.ErrConflict, which is a Hub protocol refusal.
	ErrConflict = errors.New("基线任务与期望状态不一致，未做任何修改")
	// ErrBaselineTaskMissing means there is no task and no matching quarantine
	// receipt for it.
	ErrBaselineTaskMissing = errors.New("基线任务不存在")
	// ErrBaselineTaskCorrupt means the task exists but is unreadable, invalid or of
	// an unknown version. It is never deleted automatically.
	ErrBaselineTaskCorrupt = errors.New("基线任务损坏或版本未知，拒绝删除")
	// ErrBaselineTaskUnsafe means the task path is a link, an irregular file or
	// otherwise escapes the owned live baseline layout.
	ErrBaselineTaskUnsafe = errors.New("基线任务路径不安全，拒绝删除")

	errBaselineAuditConflict = errors.New("隔离审计已存在且内容不同")
	errBaselineAuditUnsafe   = errors.New("隔离审计路径不安全")
)

// BaselineTaskView is the safe projection of one private baseline task. It
// deliberately has no native path, project directory, saved request, response
// body, nonce or log text.
type BaselineTaskView struct {
	// TaskID is the hash-derived task file identifier (sha256 of the lineage ID),
	// not a native path.
	TaskID string `json:"taskId,omitempty"`
	// LineageID and CheckpointID are opaque protocol IDs. They are set only for a
	// task that fully validates.
	LineageID    string `json:"lineageId,omitempty"`
	CheckpointID string `json:"checkpointId,omitempty"`
	State        string `json:"state,omitempty"`
	// ObjectCount is the number of private object descriptors in the task.
	ObjectCount int `json:"objectCount"`
	// LedgerFingerprint is the fingerprint frozen into the task at capture time.
	// "absent" means the lineage had no ledger then.
	LedgerFingerprint string `json:"ledgerFingerprint,omitempty"`
	// TaskSHA256 is the SHA-256 of the exact task file bytes.
	TaskSHA256 string `json:"taskSha256,omitempty"`
	// Published reports that the task records a stored Hub checkpoint.
	Published bool `json:"publishedCheckpoint"`
	// Valid is false for every corrupt or unreadable entry. Error then carries one
	// of the fixed baselineAdminError codes.
	Valid bool   `json:"valid"`
	Error string `json:"error,omitempty"`
}

// BaselineDiscardResult is the receipt of one offline discard. It always states
// that the ledger and Hub state were left unchanged; it never claims a rollback.
type BaselineDiscardResult struct {
	LineageID         string `json:"lineageId"`
	CheckpointID      string `json:"checkpointId"`
	State             string `json:"state"`
	ObjectCount       int    `json:"objectCount"`
	TaskSHA256        string `json:"taskSha256"`
	LedgerFingerprint string `json:"ledgerFingerprint"`
	// Quarantined reports that the exact task bytes are durable under
	// runner/live/baseline/discarded/.
	Quarantined bool `json:"quarantined"`
	// Removed reports that the live task file is gone (or was already gone for an
	// idempotent receipt).
	Removed bool `json:"removed"`
	// AlreadyDiscarded is true when this call found the matching quarantine of an
	// earlier successful discard and changed nothing.
	AlreadyDiscarded bool `json:"alreadyDiscarded,omitempty"`
	// LedgerUnchanged is always true. This operation never writes the ledger.
	LedgerUnchanged bool `json:"ledgerUnchanged"`
	// HubStateUnchanged is always true. This operation never contacts the Hub.
	HubStateUnchanged bool `json:"hubStateUnchanged"`
	// PublishedCheckpointRetained is true for a confirmed task: the Hub may still
	// store that package, and this operation does not remove it.
	PublishedCheckpointRetained bool `json:"publishedCheckpointRetained"`
	// PublishedCheckpointUnknown is true for a put-frozen task, whose put may have
	// reached the Hub before its answer was lost.
	PublishedCheckpointUnknown bool   `json:"publishedCheckpointUnknown,omitempty"`
	PublishedCheckpointID      string `json:"publishedCheckpointId,omitempty"`
	Message                    string `json:"message"`
}

// baselineDiscardAudit is the private, safe metadata written beside the exact
// quarantined task bytes. The timestamp is UTC. No native path, request body,
// nonce or log text is copied here.
type baselineDiscardAudit struct {
	Version           int       `json:"version"`
	Operator          string    `json:"operator"`
	At                time.Time `json:"at"`
	LineageID         string    `json:"lineageId"`
	State             string    `json:"state"`
	CheckpointID      string    `json:"checkpointId"`
	ManifestSHA256    string    `json:"manifestSha256"`
	ObjectCount       int       `json:"objectCount"`
	LedgerFingerprint string    `json:"ledgerFingerprint"`
	TaskSHA256        string    `json:"taskSha256"`
	TaskFile          string    `json:"taskFile"`
	Published         bool      `json:"publishedCheckpoint"`
	PublishedUnknown  bool      `json:"publishedCheckpointUnknown"`
	LedgerUnchanged   bool      `json:"ledgerUnchanged"`
	HubStateUnchanged bool      `json:"hubStateUnchanged"`
	Note              string    `json:"note"`
}

// OfflineBaselineTasks lists the private baseline tasks of an existing data
// directory. It takes the data-directory lock for the whole read, so it fails
// while a Runner or Hub owns the directory. It never creates the data directory,
// the live directory, the object store or a baseline directory.
func OfflineBaselineTasks(ctx context.Context, dataDir string) ([]BaselineTaskView, error) {
	base, err := baselineAdminDataDir(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	lock, err := datalock.Acquire(base)
	if err != nil {
		return nil, fmt.Errorf("无法独占数据目录：%w", err)
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()
	return offlineBaselineTasksLocked(ctx, base)
}

// OfflineDiscardBaselineTask quarantines and removes one held or refused
// baseline task. The caller must pass every value it observed from
// OfflineBaselineTasks: the lineage and checkpoint IDs, the frozen ledger
// fingerprint and the exact task SHA-256.
//
// The action acquires the data-directory lock for its entire duration. An
// occupied directory is an error, never a reason to contact the Hub or stop a
// process. Every expected value must still match a currently valid task, and the
// local ledger must still have the fingerprint frozen into that task. Otherwise
// it returns ErrConflict and changes nothing.
//
// On success the exact original task bytes are durable under
// runner/live/baseline/discarded/, the private audit metadata is durable beside
// them, and only then is the task file re-read and removed. A failed audit write
// leaves the original task in place. A failed remove keeps the audit and returns
// an error. Repeating the same call is idempotent: an existing identical
// quarantine is verified, never overwritten, and the remove is retried. A
// successful repeat is reported as an AlreadyDiscarded receipt.
//
// This does not roll back a stored checkpoint, remove Hub references, advance or
// reset the ledger, drop code evidence, stop a process, release a runtime, or
// delete any CAS file.
func OfflineDiscardBaselineTask(ctx context.Context, dataDir, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256 string) (BaselineDiscardResult, error) {
	base, err := baselineAdminDataDir(ctx, dataDir)
	if err != nil {
		return BaselineDiscardResult{}, err
	}
	lock, err := datalock.Acquire(base)
	if err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("无法独占数据目录：%w", err)
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()
	return offlineDiscardBaselineTaskHooks(ctx, base, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256, baselineDiscardHooks{})
}

// baselineAdminDataDir validates an existing canonical data directory. It
// deliberately fails for a missing path: this offline API must not create a data
// directory merely to look at it.
func baselineAdminDataDir(ctx context.Context, dataDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(dataDir) == "" {
		return "", errors.New("数据目录为空")
	}
	base, err := plainAbsolutePath(dataDir, false)
	if err != nil {
		return "", fmt.Errorf("数据目录无效：%w", err)
	}
	info, err := os.Stat(base)
	if err != nil {
		return "", fmt.Errorf("数据目录不可用：%w", err)
	}
	if !info.IsDir() {
		return "", errors.New("数据目录不是目录")
	}
	return base, nil
}

func offlineBaselineTasksLocked(ctx context.Context, base string) ([]BaselineTaskView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	liveDir := filepath.Join(base, "runner", "live")
	baselineDir := filepath.Join(liveDir, "baseline")
	views := make([]BaselineTaskView, 0)
	if _, err := plainAbsolutePath(baselineDir, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return views, nil
		}
		return nil, fmt.Errorf("基线目录无效：%w", err)
	}
	entries, err := os.ReadDir(baselineDir)
	if err != nil {
		return nil, err
	}
	// The minimal liveSync is read-only authority for validation. It is never used
	// to create an object store or to read an object.
	live := &LiveSync{dir: liveDir, objectDir: filepath.Join(base, "runner", "checkpoint-objects")}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".task.json") {
			continue
		}
		view, err := offlineBaselineTaskView(ctx, live, baselineDir, entry)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func offlineBaselineTaskView(ctx context.Context, live *LiveSync, baselineDir string, entry os.DirEntry) (BaselineTaskView, error) {
	name := entry.Name()
	id := strings.TrimSuffix(name, ".task.json")
	// Only a hash-derived name is a safe identifier. An arbitrary file name is not
	// echoed, because it could contain an operator or native label.
	if !lineage.ValidHash(id) {
		id = ""
	}
	view := BaselineTaskView{TaskID: id}
	info, err := entry.Info()
	if err != nil {
		view.Error = baselineAdminErrorUnreadable
		return view, nil
	}
	if !info.Mode().IsRegular() {
		view.Error = baselineAdminErrorNotRegular
		return view, nil
	}
	path := filepath.Join(baselineDir, name)
	if !withinPath(baselineDir, path) {
		view.Error = baselineAdminErrorPath
		return view, nil
	}
	raw, err := readCheckpointMetadataFile(ctx, path, maxBaselineAdminTaskBytes)
	if err != nil {
		if ctx.Err() != nil {
			return view, ctx.Err()
		}
		switch {
		case errors.Is(err, errCheckpointObjectTooLarge):
			view.Error = baselineAdminErrorTooLarge
		case errors.Is(err, os.ErrNotExist):
			view.Error = baselineAdminErrorMissing
		case errors.Is(err, errSourceChanged):
			view.Error = baselineAdminErrorChanged
		default:
			view.Error = baselineAdminErrorUnreadable
		}
		return view, nil
	}
	// The SHA is safe: it identifies the bytes without revealing them.
	view.TaskSHA256 = sha256Hex(raw)
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		view.Error = baselineAdminErrorJSON
		return view, nil
	}
	if header.Version != baselineTaskVersion {
		view.Error = baselineAdminErrorVersion
		return view, nil
	}
	var t baselineTask
	if err := json.Unmarshal(raw, &t); err != nil {
		view.Error = baselineAdminErrorJSON
		return view, nil
	}
	// A task must live under the hash of its own lineage. This keeps the path
	// derivable from the listed identity and rejects a file planted elsewhere.
	if t.LineageID == "" || baselineAdminTaskName(t.LineageID) != name {
		view.Error = baselineAdminErrorMismatch
		return view, nil
	}
	if err := live.validateBaselineTask(t, t.LineageID); err != nil {
		view.Error = baselineAdminErrorInvalid
		return view, nil
	}
	view.LineageID = t.LineageID
	view.CheckpointID = t.Checkpoint.ID
	view.State = t.State
	view.ObjectCount = len(t.Objects)
	view.LedgerFingerprint = t.ExpectedLedger
	view.Published = t.Stored != nil
	view.Valid = true
	return view, nil
}

// baselineDiscardHooks are test-only fault seams. Production passes the zero
// value, which uses the exclusive durable writer and no post-audit action.
type baselineDiscardHooks struct {
	write      func(context.Context, string, []byte) error
	afterAudit func(context.Context) error
}

func (h baselineDiscardHooks) writeFile(ctx context.Context, path string, data []byte) error {
	if h.write != nil {
		return h.write(ctx, path, data)
	}
	return writeBaselineQuarantineExclusive(ctx, path, data)
}

func offlineDiscardBaselineTaskHooks(ctx context.Context, base, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256 string, hooks baselineDiscardHooks) (BaselineDiscardResult, error) {
	if err := ctx.Err(); err != nil {
		return BaselineDiscardResult{}, err
	}
	if lineageID == "" {
		return BaselineDiscardResult{}, fmt.Errorf("%w：缺少租约标识", ErrConflict)
	}
	if expectedCheckpointID == "" {
		return BaselineDiscardResult{}, fmt.Errorf("%w：缺少检查点标识", ErrConflict)
	}
	if expectedLedgerFingerprint == "" {
		return BaselineDiscardResult{}, fmt.Errorf("%w：缺少游标指纹", ErrConflict)
	}
	// The task SHA is used as a quarantine file name. Validate it before any path
	// is built, so a caller cannot inject a traversal component.
	if !lineage.ValidHash(expectedTaskSHA256) {
		return BaselineDiscardResult{}, fmt.Errorf("%w：任务摘要格式无效", ErrConflict)
	}

	liveDir := filepath.Join(base, "runner", "live")
	live := &LiveSync{dir: liveDir, objectDir: filepath.Join(base, "runner", "checkpoint-objects")}
	taskPath := live.baselineTaskPath(lineageID)

	// Reject a linked or irregular path before reading. A missing task is handled
	// as a possible idempotent receipt below.
	if _, err := plainAbsolutePath(taskPath, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return offlineBaselineDiscardReceipt(ctx, liveDir, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256)
		}
		return BaselineDiscardResult{}, fmt.Errorf("%w：%v", ErrBaselineTaskUnsafe, err)
	}
	// plainAbsolutePath rejects links and irregular entries but not a directory.
	// The live task must be a regular file, so classify that case as unsafe too.
	if info, lerr := os.Lstat(taskPath); lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return offlineBaselineDiscardReceipt(ctx, liveDir, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256)
		}
		return BaselineDiscardResult{}, fmt.Errorf("%w：%v", ErrBaselineTaskUnsafe, lerr)
	} else if !info.Mode().IsRegular() {
		return BaselineDiscardResult{}, fmt.Errorf("%w：任务不是普通文件", ErrBaselineTaskUnsafe)
	}

	raw, err := readCheckpointMetadataFile(ctx, taskPath, maxBaselineAdminTaskBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return offlineBaselineDiscardReceipt(ctx, liveDir, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256)
		}
		if errors.Is(err, errCheckpointObjectTooLarge) {
			return BaselineDiscardResult{}, fmt.Errorf("%w：任务超过大小上限", ErrBaselineTaskCorrupt)
		}
		return BaselineDiscardResult{}, fmt.Errorf("%w：%v", ErrBaselineTaskCorrupt, err)
	}
	taskSHA := sha256Hex(raw)
	if taskSHA != expectedTaskSHA256 {
		return BaselineDiscardResult{}, fmt.Errorf("%w：任务摘要已变化", ErrConflict)
	}
	var t baselineTask
	if err := json.Unmarshal(raw, &t); err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：任务 JSON 无效", ErrBaselineTaskCorrupt)
	}
	if t.Version != baselineTaskVersion {
		return BaselineDiscardResult{}, fmt.Errorf("%w：任务版本未知（%d）", ErrBaselineTaskCorrupt, t.Version)
	}
	// Use the existing read-only validator on a minimal liveSync. It checks the
	// task's own consistency and never reads an object or creates an object store.
	// loadBaselineTask itself is not used because it reads without the 16 MiB cap.
	if err := live.validateBaselineTask(t, lineageID); err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：%v", ErrBaselineTaskCorrupt, err)
	}
	if t.Checkpoint.ID != expectedCheckpointID {
		return BaselineDiscardResult{}, fmt.Errorf("%w：检查点标识已变化", ErrConflict)
	}
	if t.ExpectedLedger != expectedLedgerFingerprint {
		return BaselineDiscardResult{}, fmt.Errorf("%w：任务记录的游标指纹已变化", ErrConflict)
	}
	currentLedger, err := baselineAdminLedgerFingerprint(ctx, liveDir, lineageID)
	if err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：本地游标不可读", ErrConflict)
	}
	if currentLedger != t.ExpectedLedger {
		return BaselineDiscardResult{}, fmt.Errorf("%w：本地游标已变化", ErrConflict)
	}

	result := BaselineDiscardResult{
		LineageID:         lineageID,
		CheckpointID:      t.Checkpoint.ID,
		State:             t.State,
		ObjectCount:       len(t.Objects),
		TaskSHA256:        taskSHA,
		LedgerFingerprint: t.ExpectedLedger,
		LedgerUnchanged:   true,
		HubStateUnchanged: true,
	}
	switch {
	case t.Stored != nil:
		result.PublishedCheckpointRetained = true
		result.PublishedCheckpointID = t.Stored.ID
	case t.State == baselineConfirmed:
		result.PublishedCheckpointRetained = true
		result.PublishedCheckpointID = t.Checkpoint.ID
	case t.State == baselinePutFrozen:
		// The put may have reached the Hub before its answer was lost. This
		// operation does not inspect or roll back Hub state.
		result.PublishedCheckpointUnknown = true
	}

	taskFile := expectedTaskSHA256 + ".task.json"
	auditFile := expectedTaskSHA256 + ".audit.json"
	audit := baselineDiscardAudit{
		Version: baselineAdminAuditVersion, Operator: baselineAdminOperator, At: time.Now().UTC(),
		LineageID: lineageID, State: t.State, CheckpointID: t.Checkpoint.ID,
		ManifestSHA256: t.Checkpoint.Manifest, ObjectCount: len(t.Objects),
		LedgerFingerprint: t.ExpectedLedger, TaskSHA256: taskSHA, TaskFile: taskFile,
		Published: result.PublishedCheckpointRetained, PublishedUnknown: result.PublishedCheckpointUnknown,
		LedgerUnchanged: true, HubStateUnchanged: true, Note: baselineAdminAuditNote,
	}
	discardDir := filepath.Join(liveDir, "baseline", "discarded")

	// The exact task bytes are durable before any removal is considered.
	if err := hooks.writeFile(ctx, filepath.Join(discardDir, taskFile), raw); err != nil {
		return result, fmt.Errorf("隔离任务写入失败：%w", err)
	}
	result.Quarantined = true
	// The metadata is verified on a retry instead of being overwritten, so a
	// repeated action keeps the first UTC receipt and never corrupts the audit.
	if err := ensureBaselineQuarantineAudit(ctx, filepath.Join(discardDir, auditFile), audit, hooks.writeFile); err != nil {
		return result, fmt.Errorf("隔离审计写入失败：%w", err)
	}
	if hooks.afterAudit != nil {
		if err := hooks.afterAudit(ctx); err != nil {
			return result, err
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Re-read the source under the still-held data lock. The lock makes a live
	// worker replacement impossible, but an external editor can still race us. The
	// checksum guard is the final authority before removal.
	again, err := readCheckpointMetadataFile(ctx, taskPath, maxBaselineAdminTaskBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, fmt.Errorf("%w：任务在审计后消失", ErrConflict)
		}
		return result, fmt.Errorf("%w：任务在审计后不可读", ErrConflict)
	}
	if sha256Hex(again) != expectedTaskSHA256 {
		return result, fmt.Errorf("%w：任务在审计后发生变化", ErrConflict)
	}
	if err := os.Remove(taskPath); err != nil {
		return result, fmt.Errorf("任务移除失败（隔离副本已保留）：%w", err)
	}
	_ = syncBaselineDir(filepath.Dir(taskPath))
	result.Removed = true
	result.Message = offlineBaselineDiscardMessage(result)
	return result, nil
}

// offlineBaselineDiscardReceipt returns the prior receipt when the task file is
// already gone. It succeeds only when the matching quarantine and audit still
// prove that this exact action completed. Otherwise a missing task is an error.
func offlineBaselineDiscardReceipt(ctx context.Context, liveDir, lineageID, expectedCheckpointID, expectedLedgerFingerprint, expectedTaskSHA256 string) (BaselineDiscardResult, error) {
	discardDir := filepath.Join(liveDir, "baseline", "discarded")
	taskPath := filepath.Join(discardDir, expectedTaskSHA256+".task.json")
	auditPath := filepath.Join(discardDir, expectedTaskSHA256+".audit.json")
	rawTask, err := readCheckpointMetadataFile(ctx, taskPath, maxBaselineAdminTaskBytes)
	if errors.Is(err, os.ErrNotExist) {
		return BaselineDiscardResult{}, ErrBaselineTaskMissing
	}
	if err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离副本不可读", ErrConflict)
	}
	if sha256Hex(rawTask) != expectedTaskSHA256 {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离副本摘要不符", ErrConflict)
	}
	// The quarantine receipt is trusted only after the exact task bytes validate
	// again. This keeps a tampered audit from inventing a different state or
	// published-checkpoint claim.
	var t baselineTask
	if err := json.Unmarshal(rawTask, &t); err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离副本损坏", ErrConflict)
	}
	live := &LiveSync{dir: liveDir, objectDir: filepath.Join(filepath.Dir(liveDir), "checkpoint-objects")}
	if t.Version != baselineTaskVersion || t.LineageID != lineageID ||
		t.Checkpoint.ID != expectedCheckpointID || t.ExpectedLedger != expectedLedgerFingerprint {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离副本与请求不符", ErrConflict)
	}
	if err := live.validateBaselineTask(t, lineageID); err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离副本无效", ErrConflict)
	}
	rawAudit, err := readCheckpointMetadataFile(ctx, auditPath, maxBaselineAdminTaskBytes)
	if err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离审计不可读", ErrConflict)
	}
	var audit baselineDiscardAudit
	if err := json.Unmarshal(rawAudit, &audit); err != nil {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离审计损坏", ErrConflict)
	}
	wantPublished := t.Stored != nil
	wantUnknown := t.State == baselinePutFrozen
	if audit.Version != baselineAdminAuditVersion || audit.Operator != baselineAdminOperator ||
		audit.At.IsZero() || audit.LineageID != lineageID || audit.CheckpointID != expectedCheckpointID ||
		audit.LedgerFingerprint != expectedLedgerFingerprint || audit.TaskSHA256 != expectedTaskSHA256 ||
		audit.TaskFile != expectedTaskSHA256+".task.json" || audit.State != t.State ||
		audit.ObjectCount != len(t.Objects) || audit.ManifestSHA256 != t.Checkpoint.Manifest ||
		audit.Published != wantPublished || audit.PublishedUnknown != wantUnknown {
		return BaselineDiscardResult{}, fmt.Errorf("%w：隔离审计与请求不符", ErrConflict)
	}
	result := BaselineDiscardResult{
		LineageID:                   lineageID,
		CheckpointID:                t.Checkpoint.ID,
		State:                       t.State,
		ObjectCount:                 len(t.Objects),
		TaskSHA256:                  expectedTaskSHA256,
		LedgerFingerprint:           expectedLedgerFingerprint,
		Quarantined:                 true,
		Removed:                     true,
		AlreadyDiscarded:            true,
		LedgerUnchanged:             true,
		HubStateUnchanged:           true,
		PublishedCheckpointRetained: wantPublished,
		PublishedCheckpointUnknown:  wantUnknown,
	}
	if wantPublished {
		result.PublishedCheckpointID = t.Checkpoint.ID
	}
	result.Message = "任务此前已隔离移除；Hub 已发布的检查点（如有）与本地游标均未改变"
	return result, nil
}

func offlineBaselineDiscardMessage(result BaselineDiscardResult) string {
	switch {
	case result.PublishedCheckpointRetained:
		return "任务已隔离移除；Hub 已发布的检查点保留，本地游标与 CAS 对象未改变"
	case result.PublishedCheckpointUnknown:
		return "任务已隔离移除；Hub 是否已存储该检查点未知，未执行回滚，本地游标与 CAS 对象未改变"
	default:
		return "任务已隔离移除；未回滚 Hub 检查点、未推进本地游标、未删除 CAS 对象"
	}
}

// ensureBaselineQuarantineAudit verifies an existing audit receipt by its safe
// fields, ignoring only the UTC instant. On a retry the first receipt is kept
// verbatim. A missing audit is written with the injected exclusive writer.
func ensureBaselineQuarantineAudit(ctx context.Context, path string, audit baselineDiscardAudit, write func(context.Context, string, []byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	existing, err := readCheckpointMetadataFile(ctx, path, maxBaselineAdminTaskBytes)
	if err == nil {
		var got baselineDiscardAudit
		if json.Unmarshal(existing, &got) != nil || !sameBaselineDiscardAudit(got, audit) {
			return errBaselineAuditConflict
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(audit, "", "  ")
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return write(ctx, path, raw)
}

func sameBaselineDiscardAudit(a, b baselineDiscardAudit) bool {
	return a.Version == b.Version && a.Operator == b.Operator && !a.At.IsZero() &&
		a.LineageID == b.LineageID && a.State == b.State &&
		a.CheckpointID == b.CheckpointID && a.ManifestSHA256 == b.ManifestSHA256 &&
		a.ObjectCount == b.ObjectCount && a.LedgerFingerprint == b.LedgerFingerprint &&
		a.TaskSHA256 == b.TaskSHA256 && a.TaskFile == b.TaskFile &&
		a.Published == b.Published && a.PublishedUnknown == b.PublishedUnknown &&
		a.LedgerUnchanged == b.LedgerUnchanged && a.HubStateUnchanged == b.HubStateUnchanged &&
		a.Note == b.Note
}

// writeBaselineQuarantineExclusive writes data to path only if path does not
// already exist. The bytes go to an exclusively created temporary file in the
// same directory, are fsynced, and are then hard-linked into place. The link
// fails rather than replacing an existing audit. A repeated identical write is a
// no-op; a different one is a conflict. No partially written final file is ever
// left behind by a process crash.
func writeBaselineQuarantineExclusive(ctx context.Context, path string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll follows a linked directory. Check the resolved layout before
	// creating or trusting anything inside it.
	if _, err := plainAbsolutePath(dir, false); err != nil {
		return fmt.Errorf("%w：%v", errBaselineAuditUnsafe, err)
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errBaselineAuditUnsafe
		}
		existing, err := readCheckpointMetadataFile(ctx, path, maxBaselineAdminTaskBytes)
		if err != nil {
			return err
		}
		if !bytes.Equal(existing, data) {
			return errBaselineAuditConflict
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	f, err := os.CreateTemp(dir, ".quarantine-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Link(temp, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			existing, rerr := readCheckpointMetadataFile(ctx, path, maxBaselineAdminTaskBytes)
			if rerr != nil {
				return rerr
			}
			if !bytes.Equal(existing, data) {
				return errBaselineAuditConflict
			}
			return nil
		}
		return err
	}
	// The directory entry is durable after the data. A platform that cannot sync
	// a directory still keeps the fsynced file and the atomic link.
	_ = syncBaselineDir(dir)
	return nil
}

func syncBaselineDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// baselineAdminLedgerFingerprint fingerprints the current ledger exactly as the
// baseline worker does. The ledger path is derived from the hashed lineage, and
// the read is bounded before allocation. A missing ledger is the explicit
// "absent" marker already used by baseline tasks.
func baselineAdminLedgerFingerprint(ctx context.Context, liveDir, lineageID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := baselineAdminLedgerPath(liveDir, lineageID)
	if _, err := plainAbsolutePath(path, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return baselineAbsentLedger, nil
		}
		return "", err
	}
	raw, err := readCheckpointMetadataFile(ctx, path, maxBaselineAdminTaskBytes)
	if errors.Is(err, os.ErrNotExist) {
		return baselineAbsentLedger, nil
	}
	if err != nil {
		return "", err
	}
	var ledger livesync.Ledger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		return "", err
	}
	if ledger.SourceKey != lineageID {
		return "", errors.New("增量游标记录属于其他源")
	}
	return ledgerDigest(ledger)
}

// baselineAdminLedgerPath mirrors livesync.LedgerStore's private path derivation
// (a domain-separated SHA-256 of the lineage key). Keeping it local avoids
// reading the ledger through the unbounded convenience loader.
func baselineAdminLedgerPath(liveDir, lineageID string) string {
	raw, _ := json.Marshal([]string{"ledger", lineageID})
	sum := sha256.Sum256(raw)
	return filepath.Join(liveDir, hex.EncodeToString(sum[:])+".json")
}

func baselineAdminTaskName(lineageID string) string {
	sum := sha256.Sum256([]byte(lineageID))
	return hex.EncodeToString(sum[:]) + ".task.json"
}

// Reject links at every existing component, including ancestors of DataDir.
// Missing descendants are allowed only while creating a fresh owned attempt.
func plainAbsolutePath(path string, allowMissing bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	current := abs
	for {
		info, err := os.Lstat(current)
		if err != nil {
			if !allowMissing || !os.IsNotExist(err) {
				return "", err
			}
		} else if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 {
			return "", fmt.Errorf("linked or irregular path: %s", current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return filepath.Clean(abs), nil
}

func withinPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}
