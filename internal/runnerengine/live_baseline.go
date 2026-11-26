package runnerengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// A baseline task is the durable form of one automatic full checkpoint. Capture
// runs once per task. Its result is saved before any Hub write, and every later
// step reads that saved candidate, never a new capture.
//
// Steps, each saved before the next starts:
//  1. Objects go through the live object store in manifest order: native files,
//     then code manifest and bundle, then the checkpoint manifest last. Each
//     acknowledged digest is saved at once, so a replay skips it.
//  2. checkpoint.put is saved exactly once before its first send. A lost answer
//     or a receipt mismatch replays the same bytes.
//  3. The ledger is written only from the Hub's stored package, and only while
//     the cursor still has the fingerprint recorded at freeze.
//
// Every Hub step first re-reads the lease. A changed lease, epoch, runtime or
// canonical head that moved backwards retires the task. Nothing is sent under the
// old claim again.

const baselineTaskVersion = 1

// Task states. A task moves forward only, except that a refused task stays held.
const (
	baselineFrozen       = "frozen"
	baselineObjectsAcked = "objects-acked"
	baselinePutFrozen    = "put-frozen"
	baselineConfirmed    = "confirmed"
	// baselineRefused holds a candidate the Hub refused for its content. It is not
	// sent again automatically.
	baselineRefused = "refused"
)

// baselineAbsentLedger is the expected-ledger fingerprint of a lineage with no ledger.
const baselineAbsentLedger = "absent"

// BaselineAbsentLedger is the expected-ledger fingerprint of a lineage with no ledger.
const BaselineAbsentLedger = baselineAbsentLedger

var (
	errBaselineHeld    = errors.New("基线对象未通过校验，任务保持待处理")
	errBaselineRefused = errors.New("Hub 拒绝了冻结的基线检查点，任务保持阻断")
	errBaselineBlocked = errors.New("基线游标已被其他记录改变，任务保持阻断")
	errBaselineRetired = errors.New("租约、纪元或运行时已变化，冻结的基线已退役")
)

// baselineHook is a test seam. It runs at a named commit point, and an error it
// returns stops the step there, as a crash would. Production leaves it nil.
var baselineHook func(stage string) error

// baselineTask is the durable record of one frozen candidate. It is versioned and
// stored per lineage under the live directory.
type baselineTask struct {
	Version   int           `json:"version"`
	LineageID string        `json:"lineageId"`
	State     string        `json:"state"`
	Claim     lineage.Claim `json:"claim"`
	Copy      lineage.Copy  `json:"copy"`
	RunID     string        `json:"runId"`
	// Fence is the canonical authority the candidate was captured under.
	Fence livesync.Fence `json:"fence"`
	// Project is the manifest's source working directory, frozen with the task.
	Project string `json:"project"`
	// Checkpoint is the frozen candidate. Only the one-way code drop before the put
	// is frozen may change it.
	Checkpoint lineage.Checkpoint `json:"checkpoint"`
	Objects    []baselineObject   `json:"objects"`
	// ExpectedLedger fingerprints the ledger that existed at freeze.
	ExpectedLedger string `json:"expectedLedger"`
	// Downgrade records the one-way code drop, if one happened.
	Downgrade string `json:"downgrade,omitempty"`
	// Put is the exact checkpoint.put request, saved before its first send.
	Put json.RawMessage `json:"put,omitempty"`
	// Stored is the Hub's package, confirmed by confirmedBaselineCheckpoint.
	Stored *lineage.Checkpoint `json:"stored,omitempty"`
	// Ledger is the cursor this task commits. It is saved before the cursor moves.
	Ledger *livesync.Ledger `json:"ledger,omitempty"`
	// Note is the last hold or refusal, for diagnostics.
	Note string `json:"note,omitempty"`
}

// baselineObject describes one private checkpoint object: its kind, local path,
// content digest and size, and whether it was verified and acknowledged.
type baselineObject struct {
	Kind     string `json:"kind"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Verified bool   `json:"verified"`
	Acked    bool   `json:"acked"`
}

func (l *LiveSync) baselineTaskPath(lineageID string) string {
	sum := sha256.Sum256([]byte(lineageID))
	return filepath.Join(l.dir, "baseline", hex.EncodeToString(sum[:])+".task.json")
}

// pendingBaselineTask reports whether a durable baseline task owns the lineage.
// An unreadable or invalid task counts as pending, so the scheduler runs it and
// reports the error instead of skipping the lineage.
func (l *LiveSync) pendingBaselineTask(lineageID string) bool {
	return l.baselineFacts(lineageID)
}

// loadBaselineTask reads and validates the task of a lineage. A missing file is
// not an error. A corrupt, unknown-version or inconsistent task fails closed, and
// the file is never overwritten.
func (l *LiveSync) loadBaselineTask(lineageID string) (baselineTask, bool, error) {
	raw, err := os.ReadFile(l.baselineTaskPath(lineageID))
	if errors.Is(err, os.ErrNotExist) {
		return baselineTask{}, false, nil
	}
	if err != nil {
		return baselineTask{}, false, fmt.Errorf("基线任务不可读：%w", err)
	}
	var t baselineTask
	if err := json.Unmarshal(raw, &t); err != nil {
		return baselineTask{}, false, fmt.Errorf("基线任务损坏：%w", err)
	}
	if err := l.validateBaselineTask(t, lineageID); err != nil {
		return baselineTask{}, false, err
	}
	return t, true, nil
}

// validateBaselineTask rejects any saved task that does not describe one coherent
// candidate. Load and save both run it, so a tampered file fails closed and is never
// rewritten. It reads neither the Hub nor the object files.
func (l *LiveSync) validateBaselineTask(t baselineTask, lineageID string) error {
	if t.Version != baselineTaskVersion {
		return fmt.Errorf("基线任务版本不符：%d", t.Version)
	}
	if t.LineageID != lineageID {
		return errors.New("基线任务记录属于其他租约")
	}
	switch t.State {
	case baselineFrozen, baselineObjectsAcked, baselinePutFrozen, baselineConfirmed, baselineRefused:
	default:
		return fmt.Errorf("基线任务状态未知：%s", t.State)
	}
	if err := validateBaselineAuthority(t); err != nil {
		return err
	}
	if err := validateBaselineCandidate(t.Checkpoint); err != nil {
		return err
	}
	if err := l.validateBaselineObjects(t); err != nil {
		return err
	}
	return validateBaselineStates(t)
}

// validateBaselineAuthority checks that the claim, copy, fence and expected cursor
// all describe the same lease.
func validateBaselineAuthority(t baselineTask) error {
	claim := t.Claim
	if claim.LeaseID == "" || claim.Epoch <= 0 || claim.CopyID == "" || claim.Runtime.DeviceID == "" || claim.Runtime.ID == "" {
		return errors.New("基线任务认领不完整")
	}
	if t.Copy.ID == "" || t.Copy.ID != claim.CopyID || t.Copy.LineageID != t.LineageID || t.Copy.DeviceID != claim.Runtime.DeviceID {
		return errors.New("基线任务副本与认领不一致")
	}
	if t.Checkpoint.Claim != claim {
		return errors.New("基线检查点认领与任务不一致")
	}
	if t.Fence.LeaseID != claim.LeaseID || t.Fence.ClaimEpoch != claim.Epoch || t.Fence.RuntimeGeneration != claim.Runtime.Generation {
		return errors.New("基线任务栅栏与认领不一致")
	}
	if t.Fence.HeadRecords < 0 || (t.Fence.HeadRecords > 0 && !lineage.ValidHash(t.Fence.HeadHash)) {
		return errors.New("基线任务栅栏历史头无效")
	}
	if t.ExpectedLedger != baselineAbsentLedger && !lineage.ValidHash(t.ExpectedLedger) {
		return errors.New("基线任务期望游标指纹无效")
	}
	return nil
}

// validateBaselineCandidate checks the frozen checkpoint's own fields, as the Hub
// requires them.
func validateBaselineCandidate(cp lineage.Checkpoint) error {
	if cp.ID == "" || !lineage.ValidHash(cp.Manifest) {
		return errors.New("基线检查点标识或清单无效")
	}
	if cp.NativeCut.Offset < 0 || cp.NativeCut.Records < 0 || !lineage.ValidHash(cp.NativeCut.Hash) || cp.NativeCut.AdapterVersion == "" {
		return errors.New("基线检查点原生切点无效")
	}
	if !cp.CoversThrough.Valid() {
		return errors.New("基线检查点历史头无效")
	}
	if cp.Recoverability != "partial" && cp.Recoverability != "verified" {
		return errors.New("基线检查点可恢复性无效")
	}
	if cp.CaptureMode != "live" && cp.CaptureMode != "quiesced" {
		return errors.New("基线检查点捕获模式无效")
	}
	if cp.Code != nil && (!lineage.ValidHash(cp.Code.ManifestSHA256) || !lineage.ValidHash(cp.Code.BundleSHA256) || cp.Code.CheckpointID != cp.ID) {
		return errors.New("基线代码绑定无效")
	}
	return nil
}

// validateBaselineObjects checks the descriptor list against the candidate: the
// manifest object comes last, code objects exist exactly when the binding does, and
// the native objects are exactly the digests the checkpoint lists.
func (l *LiveSync) validateBaselineObjects(t baselineTask) error {
	if len(t.Objects) == 0 {
		return errors.New("基线任务缺少对象")
	}
	last := len(t.Objects) - 1
	natives := map[string]bool{}
	codeSeen := map[string]string{}
	manifests := 0
	for i, o := range t.Objects {
		if o.Kind == "" || !lineage.ValidHash(o.SHA256) || o.Size < -1 || o.Path != l.objectPath(o.SHA256) {
			return errors.New("基线对象描述无效")
		}
		switch {
		case o.Kind == agentstate.KindManifest:
			manifests++
			if i != last || o.SHA256 != t.Checkpoint.Manifest {
				return errors.New("基线清单对象必须最后且与检查点一致")
			}
		case isBaselineCodeKind(o.Kind):
			if _, dup := codeSeen[o.Kind]; dup {
				return errors.New("基线代码对象重复")
			}
			codeSeen[o.Kind] = o.SHA256
		default:
			natives[o.SHA256] = true
		}
	}
	if manifests != 1 {
		return errors.New("基线清单对象数量无效")
	}
	if cp := t.Checkpoint; cp.Code == nil {
		if len(codeSeen) != 0 {
			return errors.New("检查点没有代码绑定却含代码对象")
		}
	} else if len(codeSeen) != 2 || codeSeen[baselineKindCodeManifest] != cp.Code.ManifestSHA256 || codeSeen[baselineKindCodeBundle] != cp.Code.BundleSHA256 {
		return errors.New("代码对象与检查点代码绑定不一致")
	}
	want := map[string]bool{}
	for _, digest := range t.Checkpoint.Objects {
		want[digest] = true
	}
	if len(natives) == 0 || len(natives) != len(want) {
		return errors.New("原生对象集合与检查点不一致")
	}
	for digest := range want {
		if !natives[digest] {
			return errors.New("原生对象集合与检查点不一致")
		}
	}
	return nil
}

// validateBaselineStates ties the optional fields to the state: a request only after
// every object is acknowledged, and stored or ledger records only once confirmed.
func validateBaselineStates(t baselineTask) error {
	hasPut := t.Put != nil
	confirmed := t.State == baselineConfirmed
	switch t.State {
	case baselineFrozen, baselineObjectsAcked:
		if hasPut {
			return errors.New("发送前的基线任务不得含检查点请求")
		}
	case baselinePutFrozen, baselineRefused, baselineConfirmed:
		if !hasPut {
			return errors.New("检查点请求状态缺少已保存的请求")
		}
	}
	if !confirmed && (t.Stored != nil || t.Ledger != nil) {
		return errors.New("只有已确认的基线可以含存储记录或游标")
	}
	if confirmed && (t.Stored == nil || t.Ledger == nil) {
		return errors.New("已确认的基线缺少存储记录或游标")
	}
	if hasPut {
		for _, o := range t.Objects {
			if !o.Acked {
				return errors.New("检查点请求早于对象确认")
			}
		}
		if err := validateBaselinePut(t); err != nil {
			return err
		}
	}
	if t.Stored != nil && (t.Stored.Archived || !lineage.SameCheckpointContent(*t.Stored, t.Checkpoint)) {
		return errors.New("存储的检查点与冻结候选不一致")
	}
	if t.Ledger != nil {
		return validateBaselineLedger(t)
	}
	return nil
}

// validateBaselinePut checks the saved request against the task it belongs to. The
// request is replayed only when every field still matches.
func validateBaselinePut(t baselineTask) error {
	q, err := decodeBaselinePut(t.Put)
	if err != nil {
		return err
	}
	if q.Version != lineage.Version || q.Action != "checkpoint.put" || q.RequestID == "" || q.LineageID != t.LineageID ||
		q.Runtime != t.Claim.Runtime || q.Claim != t.Claim || q.Copy != t.Copy ||
		q.Checkpoint == nil || !lineage.SameCheckpointContent(*q.Checkpoint, t.Checkpoint) {
		return errors.New("基线检查点请求与任务不一致")
	}
	return nil
}

// validateBaselineLedger checks that the candidate cursor names this checkpoint.
func validateBaselineLedger(t baselineTask) error {
	ledger := *t.Ledger
	cp := t.Checkpoint
	if ledger.SourceKey != t.LineageID || ledger.Baseline.CheckpointID != cp.ID || ledger.Baseline.ManifestSHA256 != cp.Manifest ||
		ledger.Offset != cp.NativeCut.Offset || ledger.Baseline.Offset != ledger.Offset ||
		!lineage.ValidHash(ledger.PrefixSHA256) || len(ledger.Hasher) == 0 {
		return errors.New("基线游标与已确认检查点不一致")
	}
	return nil
}

func (l *LiveSync) saveBaselineTask(t *baselineTask) error {
	if err := l.validateBaselineTask(*t, t.LineageID); err != nil {
		return err
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	path := l.baselineTaskPath(t.LineageID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(path, raw); err != nil {
		return err
	}
	l.invalidateBaselineTask(t.LineageID)
	return nil
}

func (l *LiveSync) removeBaselineTask(lineageID string) error {
	err := os.Remove(l.baselineTaskPath(lineageID))
	l.invalidateBaselineTask(lineageID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// captureBaselineTask resumes the lineage's task when one exists. Otherwise it
// captures and freezes a new candidate, then drives it.
func (l *LiveSync) captureBaselineTask(ctx context.Context, token string, s lineage.State, c lineage.Copy, item sessions.Session) error {
	t, ok, err := l.loadBaselineTask(s.ID)
	if err != nil {
		return err
	}
	if !ok {
		frozen, err := l.freezeBaselinePrepared(ctx, token, s, c, item)
		if err != nil {
			return err
		}
		t = frozen
	}
	return l.driveBaseline(ctx, token, &t, item)
}

// resumeBaseline drives a pending task of the lineage. It never captures. With no
// task it does nothing.
func (l *LiveSync) resumeBaseline(ctx context.Context, token, lineageID string, item sessions.Session) error {
	t, ok, err := l.loadBaselineTask(lineageID)
	if err != nil || !ok {
		return err
	}
	return l.driveBaseline(ctx, token, &t, item)
}

// driveBaseline runs the task's next steps. Each call stops at a hold, a refusal,
// a yield or a finished commit.
func (l *LiveSync) driveBaseline(ctx context.Context, token string, t *baselineTask, item sessions.Session) error {
	switch t.State {
	case baselineRefused:
		return fmt.Errorf("%w：%s", errBaselineRefused, t.Note)
	case baselineConfirmed:
		return l.commitBaseline(t)
	}
	// The cursor must still be the one recorded at freeze. Checking it first keeps
	// a conflicting baseline from sending anything.
	have, err := l.baselineLedgerState(t.LineageID)
	if err != nil {
		return err
	}
	if have != t.ExpectedLedger {
		return l.blockBaseline(t, have)
	}
	if err := l.ackBaselineObjects(ctx, token, t); err != nil {
		return err
	}
	return l.putBaseline(ctx, token, t, item)
}

// commitBaseline writes the ledger for a confirmed task and then removes the task.
// An exact candidate ledger already on disk means a crash happened after the save,
// so the task is only removed.
func (l *LiveSync) commitBaseline(t *baselineTask) error {
	if t.Ledger == nil {
		return errors.New("已确认的基线缺少游标记录")
	}
	candidate, err := ledgerDigest(*t.Ledger)
	if err != nil {
		return err
	}
	store := livesync.LedgerStore{Dir: l.dir}
	cur, ok, err := store.Load(t.LineageID)
	if err != nil {
		return err
	}
	have := baselineAbsentLedger
	if ok {
		if have, err = ledgerDigest(cur); err != nil {
			return err
		}
	}
	if have == candidate {
		return l.finishBaseline(t)
	}
	if have != t.ExpectedLedger {
		return l.blockBaseline(t, have)
	}
	if baselineHook != nil {
		if err := baselineHook("ledger-before-save"); err != nil {
			return err
		}
	}
	if err := store.Save(t.LineageID, *t.Ledger); err != nil {
		return err
	}
	if baselineHook != nil {
		if err := baselineHook("ledger-saved"); err != nil {
			return err
		}
	}
	return l.finishBaseline(t)
}

func (l *LiveSync) finishBaseline(t *baselineTask) error {
	if err := l.removeBaselineTask(t.LineageID); err != nil {
		return err
	}
	log.Printf("基线检查点已生效（%s）：%s", t.LineageID, t.Checkpoint.ID)
	return nil
}

// blockBaseline stops a task whose cursor no longer matches the freeze. The ledger
// is left alone. An unrelated ledger never wins automatically.
func (l *LiveSync) blockBaseline(t *baselineTask, have string) error {
	cause := fmt.Errorf("%w：期望旧游标 %s，实际 %s", errBaselineBlocked, t.ExpectedLedger, have)
	return l.holdBaseline(t, cause)
}

// holdBaseline records a hold reason and keeps the task.
func (l *LiveSync) holdBaseline(t *baselineTask, cause error) error {
	t.Note = cause.Error()
	if err := l.saveBaselineTask(t); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// refuseBaseline keeps a candidate the Hub refused for its content. The refusal
// is saved, and the put is not sent again on its own.
func (l *LiveSync) refuseBaseline(t *baselineTask, cause error) error {
	t.State = baselineRefused
	return l.holdBaseline(t, fmt.Errorf("%w：%v", errBaselineRefused, cause))
}

// retireBaseline removes a task after the lease, epoch or runtime changed. Nothing
// is sent under the old claim, and the ledger is not written.
func (l *LiveSync) retireBaseline(ctx context.Context, token string, t *baselineTask, cause error) error {
	_, present, err := l.reconcileBaseline(ctx, token, t)
	if err != nil {
		return err
	}
	if err := l.removeBaselineTask(t.LineageID); err != nil {
		return err
	}
	log.Printf("基线检查点已退役（%s）：%v；Hub 中精确内容存在=%t", t.LineageID, cause, present)
	return fmt.Errorf("%w：%v", errBaselineRetired, cause)
}

// baselineLedgerState fingerprints the ledger a baseline would replace.
func (l *LiveSync) baselineLedgerState(lineageID string) (string, error) {
	ledger, ok, err := livesync.LedgerStore{Dir: l.dir}.Load(lineageID)
	if err != nil {
		return "", err
	}
	if !ok {
		return baselineAbsentLedger, nil
	}
	return ledgerDigest(ledger)
}

func ledgerDigest(ledger livesync.Ledger) (string, error) {
	raw, err := json.Marshal(ledger)
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

func (l *LiveSync) objectPath(digest string) string {
	return filepath.Join(l.objectDir, digest)
}

// decodeBaselinePut reads a saved put request. It must re-encode to the exact
// same bytes, so every send carries the request that was saved.
func decodeBaselinePut(raw []byte) (lineage.Request, error) {
	var q lineage.Request
	if err := json.Unmarshal(raw, &q); err != nil {
		return lineage.Request{}, fmt.Errorf("基线检查点请求损坏：%w", err)
	}
	again, err := json.Marshal(q)
	if err != nil {
		return lineage.Request{}, err
	}
	if !bytes.Equal(again, raw) {
		return lineage.Request{}, errors.New("基线检查点请求无法逐字节重放")
	}
	return q, nil
}
