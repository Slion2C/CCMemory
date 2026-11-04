package livesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/platform/atomicfile"
)

const (
	// DeltaSchema versions the delta manifest.
	DeltaSchema = "event-delta/v1"
	// DeltaKind is the CAS kind of the delta manifest.
	DeltaKind = "event-delta"
	// DeltaScopeKind is the CAS kind of the raw byte range a delta covers.
	DeltaScopeKind = "event-delta-scope"
	// DeltaMode is fixed. Deltas are live, partial evidence.
	DeltaMode = "partial-live"
	// DeltaRecoverable is fixed. A delta alone never proves recoverability.
	DeltaRecoverable = "partial"
	// MaxScopeBytes bounds one scope object so one upload stays small.
	MaxScopeBytes = 4 * 1024 * 1024

	// Decision kinds returned by PlanDelta.
	DecisionNone     = "none"
	DecisionDelta    = "delta"
	DecisionBaseline = "new-baseline"

	// Task states. A task moves forward only; a replay resumes at its state.
	StatePlanned          = "planned"
	StateScopeUploaded    = "scope-uploaded"
	StateManifestUploaded = "manifest-uploaded"
	StateAcked            = "acked"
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

// Baseline is the last full native capture this Runner published. Deltas are
// byte ranges that follow it. Every field is compared on each tick.
type Baseline struct {
	ManifestSHA256 string   `json:"manifestSha256"`
	FileHeadHash   string   `json:"fileHeadHash"`
	Offset         int64    `json:"offset"`
	HistoryBase    string   `json:"historyBase,omitempty"`
	Dependencies   []string `json:"dependencies,omitempty"`
}

// DeltaInput is what the native source looks like now.
type DeltaInput struct {
	FileHeadHash string
	Size         int64
	HistoryBase  string
	// MissingDependencies lists baseline dependency objects that are no longer
	// available locally. Any entry forces a new baseline.
	MissingDependencies []string
}

// DeltaDecision says what to do with the source on this tick.
type DeltaDecision struct {
	Kind   string
	Reason string
	From   int64
	To     int64
}

// PlanDelta decides between no work, a byte-range delta and a new full baseline.
// A changed file head, a shorter file, a changed Codex history_base or a missing
// dependency means the baseline no longer describes the source, so it is replaced.
func PlanDelta(base Baseline, in DeltaInput) DeltaDecision {
	switch {
	case base.ManifestSHA256 == "":
		return DeltaDecision{Kind: DecisionBaseline, Reason: "no-baseline"}
	case in.FileHeadHash != base.FileHeadHash:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "file-rewritten"}
	case in.Size < base.Offset:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "file-truncated"}
	case in.HistoryBase != base.HistoryBase:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "history-base-changed"}
	case len(in.MissingDependencies) > 0:
		return DeltaDecision{Kind: DecisionBaseline, Reason: "dependency-missing"}
	case in.Size == base.Offset:
		return DeltaDecision{Kind: DecisionNone, From: base.Offset, To: base.Offset}
	}
	return DeltaDecision{Kind: DecisionDelta, From: base.Offset, To: in.Size}
}

// ReadScope returns the complete JSONL records in [from, from+maxBytes) of path,
// cut at the last newline. The returned end offset is the first byte not
// covered. A range with no complete record returns empty data and end == from.
func ReadScope(path string, from, maxBytes int64) ([]byte, int64, error) {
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
	read, err := file.ReadAt(buf, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, from, err
	}
	// The file can shrink between Stat and ReadAt. Only bytes actually read count.
	buf = buf[:read]
	last := -1
	for i := len(buf) - 1; i >= 0; i-- {
		if buf[i] == '\n' {
			last = i
			break
		}
	}
	if last < 0 {
		return nil, from, nil
	}
	return buf[:last+1], from + int64(last+1), nil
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

// DeltaManifest is the CAS object that describes one delta. Its fields tie the
// scope to a baseline, a byte range, a lease and the canonical head observed
// when the delta was planned.
type DeltaManifest struct {
	Schema       string    `json:"schema"`
	Mode         string    `json:"mode"`
	Canonical    bool      `json:"canonical"`
	Recoverable  string    `json:"recoverable"`
	BatchID      string    `json:"batchId"`
	BaseManifest string    `json:"baseManifest"`
	BaseOffset   int64     `json:"baseOffset"`
	FromOffset   int64     `json:"fromOffset"`
	ToOffset     int64     `json:"toOffset"`
	FileHeadHash string    `json:"fileHeadHash"`
	ScopeSHA256  string    `json:"scopeSha256"`
	ScopeSize    int64     `json:"scopeSize"`
	Dependencies []string  `json:"dependencies,omitempty"`
	Fence        Fence     `json:"fence"`
	CreatedAt    time.Time `json:"createdAt"`
}

// NewDeltaManifest builds the manifest for a delta decision. scope is the exact
// byte range [From, To) that the caller read.
func NewDeltaManifest(base Baseline, dec DeltaDecision, scope []byte, fence Fence, now time.Time) (DeltaManifest, error) {
	if dec.Kind != DecisionDelta {
		return DeltaManifest{}, fmt.Errorf("只有增量决策可以生成清单")
	}
	if int64(len(scope)) != dec.To-dec.From || len(scope) == 0 {
		return DeltaManifest{}, fmt.Errorf("范围字节数与决策不一致")
	}
	scopeSHA := sha256Hex(scope)
	m := DeltaManifest{
		Schema: DeltaSchema, Mode: DeltaMode, Canonical: false, Recoverable: DeltaRecoverable,
		BaseManifest: base.ManifestSHA256, BaseOffset: base.Offset,
		FromOffset: dec.From, ToOffset: dec.To, FileHeadHash: base.FileHeadHash,
		ScopeSHA256: scopeSHA, ScopeSize: int64(len(scope)),
		Dependencies: append([]string(nil), base.Dependencies...),
		Fence:        fence, CreatedAt: now.UTC(),
	}
	m.BatchID = digest(DeltaSchema, m.BaseManifest, fmt.Sprint(m.FromOffset), fmt.Sprint(m.ToOffset), scopeSHA, fmt.Sprint(fence.ClaimEpoch), fmt.Sprint(fence.RuntimeGeneration))
	return m, nil
}

// DeltaTask is one persisted delta. Replays use the same files, so a lost ACK
// retries the same batch ID and the same bytes.
type DeltaTask struct {
	ID             string        `json:"id"`
	SourceKey      string        `json:"sourceKey"`
	State          string        `json:"state"`
	Manifest       DeltaManifest `json:"manifest"`
	ManifestSHA256 string        `json:"manifestSha256"`
	ScopePath      string        `json:"scopePath"`
	ManifestPath   string        `json:"manifestPath"`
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
	if err := atomicfile.Write(t.ScopePath, scope); err != nil {
		return DeltaTask{}, err
	}
	if err := atomicfile.Write(t.ManifestPath, raw); err != nil {
		return DeltaTask{}, err
	}
	return t, nil
}
