package livesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/atomicfile"
	protolive "agentrepo/internal/protocol/live"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
)

// ErrRecordTooLarge means one complete native record is larger than the scope cap.
// Live deltas stop for this source, and nothing is reported as synced.
var ErrRecordTooLarge = errors.New("完整原生记录超过增量上限：实时增量已阻断，需要人工完整检查点")

// PublishFunc sends one persisted live.publish request and returns nil only
// after the Hub receipt names that batch. The caller decides how to send it.
type PublishFunc func(context.Context, lineage.Request) error

const (
	// DeltaSchema versions the delta manifest.
	DeltaSchema = protolive.DeltaSchema
	// DeltaKind is the CAS kind of the delta manifest.
	DeltaKind = protolive.DeltaCASKind
	// DependencyKind is the CAS kind of a sanitized companion file.
	DependencyKind = protolive.DependencyKind
	// DeltaScopeKind is the CAS kind of the sanitized byte range a delta covers.
	DeltaScopeKind = protolive.DeltaScopeKind
	// DeltaMode is fixed. Deltas are live, partial evidence.
	DeltaMode = protolive.DeltaMode
	// DeltaRecoverable is fixed. A delta alone never proves recoverability.
	DeltaRecoverable = protolive.DeltaRecoverable
	// MaxScopeBytes bounds one scope object so one upload stays small.
	MaxScopeBytes = protolive.MaxScopeBytes

	// Decision kinds returned by PlanDelta.
	DecisionNone     = "none"
	DecisionDelta    = "delta"
	DecisionBaseline = "new-baseline"
	// DecisionBlocked stops live capture for this source. Nothing is uploaded
	// and the cursor stays where it is. Only a human or a new Agent format fixes it.
	DecisionBlocked = "blocked"

	// Task states. A task moves forward only; a replay resumes at its state.
	StatePlanned          = "planned"
	StateScopeUploaded    = "scope-uploaded"
	StateManifestUploaded = "manifest-uploaded"
	// StatePublished means the Hub receipt for the live.publish request arrived.
	// Only this state lets CommitDelta move the cursor.
	StatePublished = "published"
)

var (
	// ErrFenceChanged means the lease, claim epoch or runtime generation
	// differs from the one the work was planned under.
	ErrFenceChanged = errors.New("租约、纪元或运行时代际已变化")
	// ErrHeadRegressed means the canonical history head moved backwards or
	// diverged at the same length.
	ErrHeadRegressed = errors.New("规范历史头回退或分叉")
	// ErrObjectDigest means the Hub returned a digest that differs from the local bytes.
	ErrObjectDigest = errors.New("上传对象摘要与本地内容不一致")
)

// Baseline is the last full native capture this Runner published. Deltas and
// the cursor start from it. Identity is the source file identity at capture.
type Baseline struct {
	ManifestSHA256 string          `json:"manifestSha256"`
	FileHeadHash   string          `json:"fileHeadHash"`
	Identity       string          `json:"identity"`
	Offset         int64           `json:"offset"`
	HistoryBase    string          `json:"historyBase,omitempty"`
	Dependencies   []DependencyRef `json:"dependencies,omitempty"`
	// CheckpointID is the Hub checkpoint that stored this baseline. A live
	// rebase names it, so the Hub can check that it belongs to this copy.
	CheckpointID string `json:"checkpointId,omitempty"`
}

// DependencyRef names one companion file of a session by its logical path under
// the Agent home, with the SHA-256 and size of the bytes uploaded for it.
type DependencyRef struct {
	Logical string `json:"logical"`
	// RawSHA256 is the digest of the native file. Changes are detected by it.
	RawSHA256 string `json:"rawSha256"`
	// SHA256 is the digest of the object uploaded for it: the sanitized copy for
	// live companions, or the raw bytes for a checkpoint baseline.
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// SanitizeScope is the only form of a raw native range that leaves the Runner.
// The local native file keeps its bytes; the cursor and provenance hashes still
// describe the raw bytes.
func SanitizeScope(raw []byte) []byte {
	return []byte(redact.Text(string(raw)))
}

// DeltaInput is what the native source looks like now.
type DeltaInput struct {
	FileHeadHash string
	Identity     string
	Size         int64
	HistoryBase  string
	// PrefixSHA256 is the SHA-256 of the bytes now at [0, ledger.Offset).
	PrefixSHA256 string
	// Compressed is true when the source is an archive or compressed stream.
	Compressed bool
	// MissingDependencies lists baseline dependency objects that are no longer
	// available. Any entry forces a new baseline.
	MissingDependencies []string
}

// DeltaDecision says what to do with the source on this tick.
type DeltaDecision struct {
	Kind   string
	Reason string
	From   int64
	To     int64
}

// PlanDelta compares the source with the acknowledged cursor. A change to the
// file identity, head, prefix bytes, history_base or a dependency replaces the
// baseline. A shorter file also replaces it. A compressed source blocks.
func PlanDelta(l Ledger, in DeltaInput) DeltaDecision {
	base := l.Baseline
	switch {
	case base.ManifestSHA256 == "":
		return DeltaDecision{Kind: DecisionBaseline, Reason: "no-baseline"}
	case in.Compressed:
		return DeltaDecision{Kind: DecisionBlocked, Reason: "compressed-source-unsupported"}
	case in.Identity != base.Identity:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "file-replaced"}
	case in.FileHeadHash != base.FileHeadHash:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "file-rewritten"}
	case in.Size < l.Offset:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "file-truncated"}
	case in.PrefixSHA256 != l.PrefixSHA256:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "prefix-rewritten"}
	case in.HistoryBase != base.HistoryBase:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "history-base-changed"}
	case len(in.MissingDependencies) > 0:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "dependency-missing"}
	case in.Size == l.Offset:
		return DeltaDecision{Kind: DecisionNone, From: l.Offset, To: l.Offset}
	}
	return DeltaDecision{Kind: DecisionDelta, From: l.Offset, To: in.Size}
}

// ReadScope returns the complete JSONL records in [from, from+maxBytes) of path,
// cut at the last newline. The end offset is the first byte not covered. A
// range with no complete record returns empty data and end == from. The read
// honours ctx between chunks.
func ReadScope(ctx context.Context, path string, from, maxBytes int64) ([]byte, int64, error) {
	if from < 0 || maxBytes <= 0 {
		return nil, from, fmt.Errorf("范围参数无效")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, from, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, from, err
	}
	if !info.Mode().IsRegular() {
		return nil, from, fmt.Errorf("原生会话文件类型已变化")
	}
	if from > info.Size() {
		return nil, from, fmt.Errorf("范围起点超过文件大小")
	}
	n := info.Size() - from
	if n > maxBytes {
		n = maxBytes
	}
	buf := make([]byte, n)
	read, err := readFullAt(ctx, file, buf, from)
	if err != nil {
		return nil, from, err
	}
	buf = buf[:read]
	last := -1
	for i := len(buf) - 1; i >= 0; i-- {
		if buf[i] == '\n' {
			last = i
			break
		}
	}
	if last < 0 {
		// A full window with no newline, followed by more bytes, is one complete record
		// that is larger than the scope cap. Returning nothing here would look like "no
		// change" and the source would never advance. The block is explicit and
		// persistent, and it stays until a manual full checkpoint takes over.
		if int64(len(buf)) == maxBytes && info.Size()-from > maxBytes {
			return nil, from, ErrRecordTooLarge
		}
		// A shorter tail without a newline is an incomplete record that is still being
		// written. It waits for its newline.
		return nil, from, nil
	}
	return buf[:last+1], from + int64(last+1), nil
}

// readFullAt fills buf from offset, checking ctx between chunks so a large read
// can be cancelled. The file can shrink, so only bytes actually read count.
func readFullAt(ctx context.Context, file *os.File, buf []byte, offset int64) (int, error) {
	total := 0
	for total < len(buf) {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		end := total + 1<<20
		if end > len(buf) {
			end = len(buf)
		}
		n, err := file.ReadAt(buf[total:end], offset+int64(total))
		total += n
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// Fence captures the authority a unit of live work was planned under.
type Fence struct {
	LeaseID           string `json:"leaseId"`
	ClaimEpoch        int64  `json:"claimEpoch"`
	RuntimeGeneration int64  `json:"runtimeGeneration"`
	HeadRecords       int64  `json:"headRecords"`
	HeadHash          string `json:"headHash"`
}

// CheckFence rejects work whose lease, epoch or runtime generation changed. It
// also rejects a canonical head that moved backwards or diverged at equal length.
// The head check cannot prove ancestry, so it is a monotonicity check only.
func CheckFence(planned, current Fence) error {
	if planned.LeaseID != current.LeaseID || planned.ClaimEpoch != current.ClaimEpoch || planned.RuntimeGeneration != current.RuntimeGeneration {
		return ErrFenceChanged
	}
	if current.HeadRecords < planned.HeadRecords {
		return ErrHeadRegressed
	}
	if current.HeadRecords == planned.HeadRecords && current.HeadHash != planned.HeadHash {
		return ErrHeadRegressed
	}
	return nil
}

// DeltaManifest is the CAS object that describes one delta. It contains no
// timestamps, so the same range and authority always give the same bytes. Its
// BatchID binds the lineage, copy, baseline, byte range, scope content,
// dependencies and fence.
type DeltaManifest struct {
	Schema       string `json:"schema"`
	Mode         string `json:"mode"`
	Canonical    bool   `json:"canonical"`
	Recoverable  string `json:"recoverable"`
	BatchID      string `json:"batchId"`
	LineageID    string `json:"lineageId"`
	CopyID       string `json:"copyId"`
	BaseManifest string `json:"baseManifest"`
	BaseOffset   int64  `json:"baseOffset"`
	FromOffset   int64  `json:"fromOffset"`
	ToOffset     int64  `json:"toOffset"`
	FromPrefix   string `json:"fromPrefixSha256"`
	FileHeadHash string `json:"fileHeadHash"`
	// RawSHA256 and RawSize describe the native bytes [From, To). They prove the
	// cursor advance without uploading those bytes.
	RawSHA256 string `json:"rawSha256"`
	RawSize   int64  `json:"rawSize"`
	// ScopeSHA256 and ScopeSize describe the sanitized object actually uploaded.
	ScopeSHA256       string          `json:"scopeSha256"`
	ScopeSize         int64           `json:"scopeSize"`
	DependencyUpdates []DependencyRef `json:"dependencyUpdates,omitempty"`
	Fence             Fence           `json:"fence"`
}

// NewDeltaManifest builds the manifest for a delta decision. scope is the exact
// byte range [From, To) that the caller read, and From must be the cursor.
func NewDeltaManifest(l Ledger, dec DeltaDecision, raw []byte, fence Fence, lineageID, copyID string) (DeltaManifest, error) {
	return NewDeltaManifestWithUpdates(l, dec, raw, nil, fence, lineageID, copyID)
}

// NewDeltaManifestWithUpdates is NewDeltaManifest for a delta that also publishes
// changed companion files. raw may be empty only when updates are present, which
// is a dependency-only delta with From == To.
func NewDeltaManifestWithUpdates(l Ledger, dec DeltaDecision, raw []byte, updates []DependencyRef, fence Fence, lineageID, copyID string) (DeltaManifest, error) {
	if dec.Kind != DecisionDelta && !(dec.Kind == DecisionNone && len(updates) > 0) {
		return DeltaManifest{}, fmt.Errorf("只有增量或依赖变化可以生成清单")
	}
	if dec.From != l.Offset {
		return DeltaManifest{}, fmt.Errorf("增量起点与游标不一致")
	}
	if int64(len(raw)) != dec.To-dec.From {
		return DeltaManifest{}, fmt.Errorf("范围字节数与决策不一致")
	}
	if len(raw) == 0 && len(updates) == 0 {
		return DeltaManifest{}, fmt.Errorf("空增量必须包含依赖变化")
	}
	sanitized := SanitizeScope(raw)
	base := l.Baseline
	scopeSHA := sha256Hex(sanitized)
	m := DeltaManifest{
		Schema: DeltaSchema, Mode: DeltaMode, Canonical: false, Recoverable: DeltaRecoverable,
		LineageID: lineageID, CopyID: copyID,
		BaseManifest: base.ManifestSHA256, BaseOffset: base.Offset,
		FromOffset: dec.From, ToOffset: dec.To, FromPrefix: l.PrefixSHA256,
		FileHeadHash: base.FileHeadHash,
		RawSHA256:    sha256Hex(raw), RawSize: int64(len(raw)),
		ScopeSHA256: scopeSHA, ScopeSize: int64(len(sanitized)),
		DependencyUpdates: append([]DependencyRef(nil), updates...),
		Fence:             fence,
	}
	m.BatchID = digest(DeltaSchema, lineageID, copyID, m.BaseManifest, fmt.Sprint(m.FromOffset), fmt.Sprint(m.ToOffset), m.FromPrefix, m.RawSHA256, scopeSHA, dependencyDigest(updates), fence.LeaseID, fmt.Sprint(fence.ClaimEpoch), fmt.Sprint(fence.RuntimeGeneration), fence.HeadHash, fmt.Sprint(fence.HeadRecords))
	return m, nil
}

func dependencyDigest(refs []DependencyRef) string {
	raw, _ := json.Marshal(refs)
	return sha256Hex(raw)
}

// DeltaTask is one persisted delta. Replays use the same files, so a lost ACK
// retries the same batch ID and the same bytes.
type DeltaTask struct {
	// LocalVersion zero keeps the legacy contract: dependencies were uploaded
	// before this task was saved. Version one freezes and acknowledges them here.
	LocalVersion      int                `json:"localVersion,omitempty"`
	DependencyObjects []DependencyObject `json:"dependencyObjects,omitempty"`
	ID                string             `json:"id"`
	SourceKey         string             `json:"sourceKey"`
	State             string             `json:"state"`
	Manifest          DeltaManifest      `json:"manifest"`
	ManifestSHA256    string             `json:"manifestSha256"`
	ScopePath         string             `json:"scopePath"`
	ManifestPath      string             `json:"manifestPath"`
	// Publish is the live.publish request for the manifest. It is saved with the
	// task before any upload, so a replay sends the same request bytes.
	Publish *lineage.Request `json:"publish,omitempty"`
}

// PublishDelta sends the task's live.publish request after its manifest is
// uploaded, then records StatePublished. A failed publish keeps the task at
// manifest-uploaded, so the next call resends the same request.
func PublishDelta(ctx context.Context, publish PublishFunc, ts TaskStore, t DeltaTask) (DeltaTask, error) {
	if err := validateDeltaTask(t, ts.Dir); err != nil {
		return t, err
	}
	if t.State == StatePublished {
		return t, nil
	}
	if t.State != StateManifestUploaded {
		return t, fmt.Errorf("任务尚未完成上传")
	}
	if t.Publish == nil || t.Publish.Live == nil {
		return t, fmt.Errorf("增量任务缺少发布请求")
	}
	if t.Publish.Live.BatchID != t.Manifest.BatchID || t.Publish.Live.Kind != lineage.KindDelta || t.Publish.Live.Object.SHA256 != t.ManifestSHA256 {
		return t, fmt.Errorf("发布请求与增量清单不一致")
	}
	if err := publish(ctx, *t.Publish); err != nil {
		return t, err
	}
	t.State = StatePublished
	if err := ts.Save(t); err != nil {
		return t, err
	}
	return t, nil
}

// ObjectStore uploads a local file as a content-addressed object and returns
// its SHA-256. An existing object with the same digest is not uploaded again.
type ObjectStore interface {
	PutFile(ctx context.Context, kind, path string) (string, error)
}

// NewDeltaTask stores the scope and manifest files of a delta in dir and returns
// the task in the planned state. Equal inputs always give equal files.
func NewDeltaTask(dir, sourceKey string, m DeltaManifest, scope []byte) (DeltaTask, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return DeltaTask{}, err
	}
	t := DeltaTask{
		ID: m.BatchID, SourceKey: sourceKey, State: StatePlanned, Manifest: m,
		ManifestSHA256: sha256Hex(raw),
		ScopePath:      filepath.Join(dir, m.BatchID+".scope"),
		ManifestPath:   filepath.Join(dir, m.BatchID+".manifest"),
	}
	// Only the sanitized bytes are staged. The raw bytes stay in the native file.
	if err := atomicfile.Write(t.ScopePath, SanitizeScope(scope)); err != nil {
		return DeltaTask{}, err
	}
	if err := atomicfile.Write(t.ManifestPath, raw); err != nil {
		return DeltaTask{}, err
	}
	return t, nil
}
