package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"agentrepo/internal/platform/atomicfile"
)

var (
	// ErrLedgerMismatch means a commit does not start at the stored cursor.
	ErrLedgerMismatch = errors.New("增量游标与任务起点不一致")
	// ErrPrefixTooLarge means verifying the acknowledged prefix would read more
	// than the configured limit. The caller must stop rather than skip the check.
	ErrPrefixTooLarge = errors.New("已确认前缀超过校验上限")
	// ErrPrefixShort means the file is shorter than the acknowledged cursor.
	ErrPrefixShort = errors.New("原生文件短于已确认游标")
)

// Ledger is the durable live cursor of one lineage. Offset is the native byte
// offset the Hub acknowledged. PrefixSHA256 is the SHA-256 of [0, Offset). Hasher
// is the SHA-256 state at Offset, so a commit extends the digest without rereading.
type Ledger struct {
	SourceKey    string   `json:"sourceKey"`
	Baseline     Baseline `json:"baseline"`
	Offset       int64    `json:"offset"`
	PrefixSHA256 string   `json:"prefixSha256"`
	Hasher       []byte   `json:"hasher"`
	// LivePublished is the baseline checkpoint whose delta chain the Hub has
	// accepted. A baseline that differs from it needs a rebase delta.
	LivePublished string `json:"livePublished,omitempty"`
}

// LedgerStore keeps one ledger file per lineage key.
type LedgerStore struct{ Dir string }

func (s LedgerStore) path(key string) string {
	return filepath.Join(s.Dir, digest("ledger", key)+".json")
}

// Load returns the ledger for key. ok is false when none exists yet.
func (s LedgerStore) Load(key string) (Ledger, bool, error) {
	raw, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return Ledger{}, false, nil
	}
	if err != nil {
		return Ledger{}, false, err
	}
	var l Ledger
	if err := json.Unmarshal(raw, &l); err != nil {
		return Ledger{}, false, fmt.Errorf("增量游标记录损坏：%w", err)
	}
	if l.SourceKey != key {
		return Ledger{}, false, fmt.Errorf("增量游标记录属于其他源")
	}
	return l, true, nil
}

// Save writes the ledger atomically.
func (s LedgerStore) Save(key string, l Ledger) error {
	l.SourceKey = key
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicfile.Write(s.path(key), raw)
}

// PrefixDigest hashes the first n bytes of path and returns the hex digest and
// the hash state at n, in the same format as Ledger.Hasher. A value of n above
// maxBytes returns ErrPrefixTooLarge before the file is opened. The file is
// then read by MultiPrefixDigest, so a negative n returns ErrPrefixInvalid, a
// file shorter than n returns ErrPrefixShort, and ctx is checked before the
// open and before each read. On error the digest and state are empty.
func PrefixDigest(ctx context.Context, path string, n, maxBytes int64) (string, []byte, error) {
	if n > maxBytes {
		return "", nil, ErrPrefixTooLarge
	}
	if err := checkPrefixCut(n); err != nil {
		return "", nil, err
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer file.Close()
	proofs, err := MultiPrefixDigest(ctx, file, []int64{n})
	if err != nil {
		return "", nil, err
	}
	proof := proofs[n]
	return proof.SHA256, proof.Hasher, nil
}

func sumHex(h hash.Hash) string { return fmt.Sprintf("%x", h.Sum(nil)) }

// LooksCompressed reports whether the first bytes of a source are an archive or
// compressed stream. Such sources are not appended to, so they block live capture.
func LooksCompressed(head []byte) bool {
	magics := [][]byte{
		{0x1f, 0x8b},                  // gzip
		{0x28, 0xb5, 0x2f, 0xfd},      // zstd
		{0xfd, '7', 'z', 'X', 'Z', 0}, // xz
		{'B', 'Z', 'h'},               // bzip2
		{'P', 'K', 0x03, 0x04},        // zip
		{'7', 'z', 0xbc, 0xaf, 0x27},  // 7z
	}
	for _, m := range magics {
		if bytes.HasPrefix(head, m) {
			return true
		}
	}
	return false
}

// CommitDelta advances the cursor after the manifest upload finished. The
// ledger is saved before the task is removed, so a crash between the two steps
// leaves a task that the next call sees as already committed.
func CommitDelta(ts TaskStore, ls LedgerStore, key string, l Ledger, t DeltaTask, nativePath string) (Ledger, error) {
	if err := validateDeltaTask(t, ts.Dir); err != nil {
		return l, err
	}
	m := t.Manifest
	// The cursor moves only after the Hub receipt for this delta (StatePublished).
	if t.State != StatePublished {
		return l, fmt.Errorf("任务尚未发布，游标保持不变")
	}
	if l.Offset == m.ToOffset && m.FromOffset != m.ToOffset {
		return l, ts.Remove(t)
	}
	if l.Offset != m.FromOffset || l.PrefixSHA256 != m.FromPrefix || len(l.Hasher) == 0 {
		return l, ErrLedgerMismatch
	}
	// The cursor advances over the raw native bytes. They are read again from the
	// native file and checked against the digest the manifest committed to.
	raw, err := readNativeRange(nativePath, m.FromOffset, m.ToOffset)
	if err != nil {
		return l, err
	}
	if sha256Hex(raw) != m.RawSHA256 || int64(len(raw)) != m.RawSize {
		return l, ErrObjectDigest
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(l.Hasher); err != nil {
		return l, err
	}
	h.Write(raw)
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return l, err
	}
	next := l
	next.Offset = m.ToOffset
	next.PrefixSHA256 = sumHex(h)
	next.Hasher = state
	next.Baseline.Dependencies = mergeDependencies(l.Baseline.Dependencies, m.DependencyUpdates)
	if t.Publish != nil && t.Publish.Live != nil && t.Publish.Live.Rebase {
		next.LivePublished = t.Publish.Live.BaselineCheckpointID
	}
	if err := ls.Save(key, next); err != nil {
		return l, err
	}
	return next, ts.Remove(t)
}

// readNativeRange returns the native bytes [from, to). A shorter or changed file
// fails, so the cursor never advances over bytes that are no longer present.
func readNativeRange(path string, from, to int64) ([]byte, error) {
	if to < from {
		return nil, ErrLedgerMismatch
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	buf := make([]byte, to-from)
	if _, err := io.ReadFull(io.NewSectionReader(file, from, to-from), buf); err != nil {
		return nil, ErrPrefixShort
	}
	return buf, nil
}

// mergeDependencies replaces entries by logical path, keeping the others.
func mergeDependencies(current, updates []DependencyRef) []DependencyRef {
	byPath := map[string]DependencyRef{}
	for _, r := range current {
		byPath[r.Logical] = r
	}
	for _, r := range updates {
		byPath[r.Logical] = r
	}
	out := make([]DependencyRef, 0, len(byPath))
	for _, r := range byPath {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Logical < out[j].Logical })
	return out
}

// ErrBudgetRequestTooLarge means one attempted reservation cannot fit even in
// an empty budget window. Waiting for a new window cannot resolve this condition.
// Most callers reserve a wire request; legacy baseline capture reserves a package.
var ErrBudgetRequestTooLarge = errors.New("budget_request_too_large")

// BudgetCapacityError records the request and configured capacity separately
// from its stable public error string. Callers must retain pending work rather
// than silently rewriting or dropping a request that may already have been sent.
type BudgetCapacityError struct {
	Requested int64
	Limit     int64
}

func (e *BudgetCapacityError) Error() string { return ErrBudgetRequestTooLarge.Error() }
func (e *BudgetCapacityError) Unwrap() error { return ErrBudgetRequestTooLarge }

// BudgetStore persists a byte budget per window across restarts. Every upload
// attempt charges its size here, including retries and baseline publication.
type BudgetStore struct{ Path string }

type budgetState struct {
	WindowStart time.Time `json:"windowStart"`
	Used        int64     `json:"used"`
}

// Reserve charges n bytes when they fit in the current window. Insufficient
// remaining allowance returns false, nil; a request larger than the capacity
// returns BudgetCapacityError without touching the persisted window.
func (b BudgetStore) Reserve(now time.Time, n, max int64, window time.Duration) (bool, error) {
	if n < 0 || max < 0 || window <= 0 {
		return false, fmt.Errorf("invalid budget parameters: request and limit must be nonnegative and window must be positive")
	}
	if n > max {
		return false, &BudgetCapacityError{Requested: n, Limit: max}
	}
	var st budgetState
	raw, err := os.ReadFile(b.Path)
	switch {
	case err == nil:
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return false, fmt.Errorf("流量预算记录损坏：expected object")
		}
		var header struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return false, fmt.Errorf("流量预算记录损坏：%w", err)
		}
		if header.Version == 2 {
			// Compatibility callers share usage without erasing the service
			// hierarchy or its next-window reservation.
			return (EgressStore{Path: b.Path}).Reserve(now, n, max, window, FlowID{})
		}
		if header.Version != 0 {
			return false, fmt.Errorf("流量预算记录版本不受支持：%d", header.Version)
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return false, fmt.Errorf("流量预算记录损坏：%w", err)
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return false, err
	}
	if st.Used < 0 {
		return false, fmt.Errorf("流量预算记录损坏：used must not be negative")
	}
	if st.WindowStart.IsZero() || now.Sub(st.WindowStart) >= window {
		st = budgetState{WindowStart: now}
	}
	// A reduced limit does not forgive usage from the current window. Subtract
	// only after checking Used <= max, avoiding overflow in Used+n near MaxInt64.
	if st.Used > max || n > max-st.Used {
		return false, saveBudget(b.Path, st)
	}
	st.Used += n
	return true, saveBudget(b.Path, st)
}

func saveBudget(path string, st budgetState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, raw)
}
