package lineage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"agentrepo/internal/sessions"
)

// Live uploads are low-bandwidth evidence: a redacted projection of messages
// and raw event deltas. Both kinds are stored as items with their own heads.
// Neither kind advances HistoryHead, proves recoverability, or yields READY.
const (
	KindProjection = "projection"
	KindDelta      = "delta"

	AuthorityHistoryOnly = "history-only"
	AuthorityPartial     = "partial"

	// These mirror the Runner's envelope contract. The Hub validates bytes it
	// receives; it never imports the Runner's live sync package.
	LiveProjectionSchema = "history-projection/v1"
	LiveProjectionMode   = "history-only"
	LiveDeltaSchema      = "event-delta/v1"
	LiveDeltaMode        = "partial-live"
	LiveDeltaRecoverable = "partial"

	liveProjectionKind = "history-projection"
	liveDeltaKind      = "event-delta"
	liveDeltaScopeKind = "event-delta-scope"
	liveDeltaDepKind   = "event-delta-dep"

	// MaxLiveRecords and MaxLiveRawBytes bound one projection envelope, as the
	// Runner planner does. A single oversized record may still be sent alone.
	MaxLiveRecords   = 256
	MaxLiveRawBytes  = 512 * 1024
	maxLiveScope     = 4 * 1024 * 1024
	maxLiveManifest  = 1 << 20
	maxLivePageLimit = 256
	maxLiveSearchLim = 128
	maxLiveQuery     = 256
)

// CapabilityLivePrefixFence is advertised in Snapshot when this Hub accepts
// LiveFenceModePrefix. Clients send the opt-in mode only after seeing it.
const CapabilityLivePrefixFence = "live-prefix-fence/v1"

// CapabilityLiveQuotaStatus is advertised in Snapshot when this Hub accepts the
// "quota" live diagnostic code. Runners send that code only after seeing it.
// An older Hub rejects the code, so a runner downgrades it to "unknown" first.
const CapabilityLiveQuotaStatus = "live-quota-status/v1"

// CapabilityConnectOnly is advertised in Snapshot when this Hub enforces the
// connect-only transport policy. A Runner enables the policy only after seeing
// it; a peer without the capability refuses the policy instead of silently
// falling back to uploading history.
const CapabilityConnectOnly = "connect-only/v1"

// LiveFenceModePrefix is an opt-in live.publish fence. Its ExpectedHead is the
// canonical head the batch was planned at. That head may be older than the tip,
// as long as it is still a canonical record of the same lineage.
const LiveFenceModePrefix = "prefix-v1"

// LiveObject names one content-addressed object by digest and exact size.
type LiveObject struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// LivePublish is the body of a live.publish action. Manifest holds the exact
// bytes of the manifest CAS object. The Hub hashes those bytes against Object
// and checks the object row, so it needs no read access to the object store.
type LivePublish struct {
	Kind                 string     `json:"kind"`
	BatchID              string     `json:"batchId"`
	Rebase               bool       `json:"rebase,omitempty"`
	BaselineCheckpointID string     `json:"baselineCheckpointId,omitempty"`
	Object               LiveObject `json:"object"`
	Manifest             []byte     `json:"manifest"`
	// FenceMode is empty for the exact-head fence, which requires ExpectedHead to
	// be the current canonical tip. LiveFenceModePrefix is the opt-in mode.
	FenceMode string `json:"fenceMode,omitempty"`
}

// NewLivePublish builds the request body for manifest bytes that are already
// staged as a CAS object. The digest and size are computed from the bytes.
func NewLivePublish(kind, batchID string, manifest []byte, rebase bool, baselineCheckpointID string) *LivePublish {
	sum := sha256.Sum256(manifest)
	return &LivePublish{
		Kind: kind, BatchID: batchID, Rebase: rebase, BaselineCheckpointID: baselineCheckpointID,
		Object: LiveObject{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(manifest))}, Manifest: manifest,
	}
}

// LiveReceipt is the acknowledged result of one accepted live batch. It names
// the authority it carries and always states that it is not canonical.
type LiveReceipt struct {
	Kind        string `json:"kind"`
	BatchID     string `json:"batchId"`
	Authority   string `json:"authority"`
	Canonical   bool   `json:"canonical"`
	Recoverable bool   `json:"recoverable"`
	Generation  int64  `json:"generation"`
	Offset      int64  `json:"offset"`
	Records     int64  `json:"records"`
	Hash        string `json:"hash"`
	Items       int    `json:"items"`
}

// LiveHead is the position of one copy in one live stream. Projection heads
// use the Runner's record chain. Delta heads count accepted deltas and chain
// their batch IDs. Neither proves ancestry of native bytes.
type LiveHead struct {
	LineageID            string `json:"lineageId"`
	CopyID               string `json:"copyId"`
	Kind                 string `json:"kind"`
	Generation           int64  `json:"generation"`
	Offset               int64  `json:"offset"`
	Records              int64  `json:"records"`
	Hash                 string `json:"hash"`
	BaseManifest         string `json:"baseManifest,omitempty"`
	BaselineCheckpointID string `json:"baselineCheckpointId,omitempty"`
	// BaseOffset is the native cut the baseline starts at. It is set by the rebase
	// and kept by every later delta, so the cursor chain stays bound to one baseline.
	BaseOffset int64 `json:"baseOffset,omitempty"`
}

// LiveItem is one stored projection record or one stored delta. Authority is
// filled when the item is read, from its kind.
type LiveItem struct {
	Seq        int64                 `json:"seq"`
	Kind       string                `json:"kind"`
	CopyID     string                `json:"copyId"`
	BatchID    string                `json:"batchId"`
	Authority  string                `json:"authority,omitempty"`
	Projection *LiveProjectionRecord `json:"projection,omitempty"`
	Delta      *LiveDeltaItem        `json:"delta,omitempty"`
	// Provenance ties the item to the generation and baseline it was accepted under.
	// A later rebase starts a new generation, so earlier items stay identifiable
	// instead of looking like one continuous history.
	Generation           int64  `json:"generation"`
	ManifestSHA256       string `json:"manifestSha256"`
	BaselineCheckpointID string `json:"baselineCheckpointId,omitempty"`
	BaseOffset           int64  `json:"baseOffset,omitempty"`
}

// LiveProjectionRecord is the JSON shape of one projected record, both in the
// manifest and in storage.
type LiveProjectionRecord struct {
	RecordID  string                   `json:"recordId"`
	Offset    int64                    `json:"offset"`
	EndOffset int64                    `json:"endOffset"`
	RawHash   string                   `json:"rawHash"`
	Omitted   bool                     `json:"omitted,omitempty"`
	Messages  []sessions.SyncedMessage `json:"messages"`
}

// LiveDeltaItem records the sanitized range and companion objects of one delta.
type LiveDeltaItem struct {
	FromOffset   int64            `json:"fromOffset"`
	ToOffset     int64            `json:"toOffset"`
	RawSHA256    string           `json:"rawSha256"`
	RawSize      int64            `json:"rawSize"`
	ScopeSHA256  string           `json:"scopeSha256"`
	ScopeSize    int64            `json:"scopeSize"`
	Dependencies []LiveDependency `json:"dependencies,omitempty"`
}

// LiveDependency is one companion file uploaded with a delta.
type LiveDependency struct {
	Logical   string `json:"logical"`
	RawSHA256 string `json:"rawSha256"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}

// LivePage is one page of items of one kind, ordered by Seq.
type LivePage struct {
	Kind      string     `json:"kind"`
	Authority string     `json:"authority"`
	Items     []LiveItem `json:"items"`
	Next      int64      `json:"next"`
	HasMore   bool       `json:"hasMore"`
}

// LiveSearch returns projection hits. Every hit is labelled history-only.
type LiveSearch struct {
	Query     string     `json:"query"`
	Authority string     `json:"authority"`
	Hits      []LiveItem `json:"hits"`
}

// LiveFence is the authority a manifest was planned under. It must match the
// current lease, epoch, runtime generation and canonical head.
type LiveFence struct {
	LeaseID           string `json:"leaseId"`
	ClaimEpoch        int64  `json:"claimEpoch"`
	RuntimeGeneration int64  `json:"runtimeGeneration"`
	HeadRecords       int64  `json:"headRecords"`
	HeadHash          string `json:"headHash"`
}

// LiveCursor is one projection position, matching the Runner's ProjectionHead.
type LiveCursor struct {
	Offset  int64  `json:"offset"`
	Records int64  `json:"records"`
	Head    string `json:"head"`
}

// LiveProjectionManifest is the projection envelope. Canonical and Recoverable
// must be false, and Mode must be history-only.
type LiveProjectionManifest struct {
	Schema       string                 `json:"schema"`
	Mode         string                 `json:"mode"`
	Canonical    bool                   `json:"canonical"`
	Recoverable  bool                   `json:"recoverable"`
	BatchID      string                 `json:"batchId"`
	SourceKey    string                 `json:"sourceKey"`
	Generation   int64                  `json:"generation"`
	FileHead     string                 `json:"fileHeadHash"`
	Rebase       bool                   `json:"rebase"`
	Identity     string                 `json:"identity,omitempty"`
	PrefixSHA256 string                 `json:"prefixSha256,omitempty"`
	Fence        LiveFence              `json:"fence"`
	Start        LiveCursor             `json:"start"`
	End          LiveCursor             `json:"end"`
	Records      []LiveProjectionRecord `json:"records"`
}

// LiveDeltaManifest describes one delta. Its scope and dependency objects must
// already be stored under this copy before the manifest is published.
type LiveDeltaManifest struct {
	Schema            string           `json:"schema"`
	Mode              string           `json:"mode"`
	Canonical         bool             `json:"canonical"`
	Recoverable       string           `json:"recoverable"`
	BatchID           string           `json:"batchId"`
	LineageID         string           `json:"lineageId"`
	CopyID            string           `json:"copyId"`
	BaseManifest      string           `json:"baseManifest"`
	BaseOffset        int64            `json:"baseOffset"`
	FromOffset        int64            `json:"fromOffset"`
	ToOffset          int64            `json:"toOffset"`
	FromPrefix        string           `json:"fromPrefixSha256"`
	FileHeadHash      string           `json:"fileHeadHash"`
	RawSHA256         string           `json:"rawSha256"`
	RawSize           int64            `json:"rawSize"`
	ScopeSHA256       string           `json:"scopeSha256"`
	ScopeSize         int64            `json:"scopeSize"`
	DependencyUpdates []LiveDependency `json:"dependencyUpdates,omitempty"`
	Fence             LiveFence        `json:"fence"`
}

// objectRef is a CAS object that a publish depends on. The transaction
// verifies each one against this copy's ownership before any write.
type objectRef struct {
	sha  string
	size int64
	kind string
}

func authorityOf(kind string) string {
	if kind == KindDelta {
		return AuthorityPartial
	}
	return AuthorityHistoryOnly
}

func validKind(kind string) bool { return kind == KindProjection || kind == KindDelta }

// validFenceMode accepts the exact-head default and the prefix opt-in. Any other
// name is refused, so an unknown mode can never fall back to a weaker check.
func validFenceMode(mode string) bool { return mode == "" || mode == LiveFenceModePrefix }

// manifestKind is the CAS kind under which the manifest object of a kind is stored.
func manifestKind(kind string) string {
	if kind == KindDelta {
		return liveDeltaKind
	}
	return liveProjectionKind
}

// liveChain extends a chain by one element. The projection chain uses the
// Runner's raw record hash, so the same bytes produce the same head.
func liveChain(prev, element string) string {
	sum := sha256.Sum256([]byte(prev + "\n" + element))
	return hex.EncodeToString(sum[:])
}

func decodeStrict[T any](raw []byte, out *T) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return ErrConflict
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrConflict
	}
	return nil
}

// checkLiveFence compares a manifest fence with the current authority. A lease,
// epoch or runtime change is a fence. A head change means the work was planned
// against a different canonical history. anchor is the head the fence must name:
// the current tip in exact mode, or the planned ExpectedHead in prefix mode.
func checkLiveFence(state *State, f LiveFence, anchor Head) error {
	l := state.Lease
	if l == nil || f.LeaseID != l.LeaseID || f.ClaimEpoch != l.Epoch || f.RuntimeGeneration != l.Runtime.Generation {
		return ErrFenced
	}
	if f.HeadRecords != anchor.Records || f.HeadHash != anchor.Hash {
		return ErrConflict
	}
	return nil
}

// checkBaseline accepts a rebase only with a checkpoint of this copy. The
// reference must be new, so a rebase cannot reuse the previous baseline.
func checkBaseline(state *State, copy Copy, id, previous, manifestBase string) error {
	cp, ok := state.Checkpoints[id]
	if id == "" || !ok || cp.Archived || cp.Claim.CopyID != copy.ID || id == previous {
		return ErrConflict
	}
	if manifestBase != "" && cp.Manifest != manifestBase {
		return ErrConflict
	}
	return nil
}

// livePublish validates one batch inside the Apply transaction. It writes items
// and the live head, or nothing. The canonical HistoryHead is never touched.
func (s *Service) livePublish(tx Transaction, state *State, copy Copy, q Request) (Result, error) {
	l := q.Live
	if l == nil || !validID(l.BatchID) || !validKind(l.Kind) || !validFenceMode(l.FenceMode) {
		return Result{}, ErrConflict
	}
	if l.Object.Size != int64(len(l.Manifest)) || l.Object.Size <= 0 || l.Object.Size > maxLiveManifest || !ValidHash(l.Object.SHA256) {
		return Result{}, ErrConflict
	}
	if sum := sha256.Sum256(l.Manifest); hex.EncodeToString(sum[:]) != l.Object.SHA256 {
		return Result{}, ErrConflict
	}
	// A baseline ID belongs only to a rebase. A delta rebase must name one: deltas
	// are native-byte ranges. A projection rebase needs none, because the projection
	// is history-only text and never depends on a native checkpoint.
	if (!l.Rebase && l.BaselineCheckpointID != "") || (l.Rebase && l.BaselineCheckpointID == "" && l.Kind == KindDelta) {
		return Result{}, ErrConflict
	}
	// A lost ACK can arrive after the canonical head moved on. The batch was
	// fully validated when it was accepted, so an identical replay returns that
	// receipt. Lease and runtime fences were already checked by Apply.
	batch := q
	batch.RequestID, batch.RequestHash = "", ""
	digest := HashRequest(batch)
	old, err := tx.LiveBatch(state.ID, l.Kind, l.BatchID)
	if err == nil {
		if old.Hash != digest {
			return Result{}, ErrConflict
		}
		return old.Result, nil
	}
	if !errors.Is(err, ErrMissing) {
		return Result{}, err
	}
	if state.Lease == nil {
		return Result{}, ErrFenced
	}
	if q.RunID != "" {
		run, ok := state.Runs[q.RunID]
		if state.Lease.RunID != q.RunID || state.CurrentRun != q.RunID || !ok || run.Runtime != q.Runtime || run.CopyID != copy.ID {
			return Result{}, ErrFenced
		}
		if run.State != "running" && run.State != "stopping" {
			return Result{}, ErrConflict
		}
	} else if state.Lease.Mode != "observed" || state.Lease.RunID != "" {
		return Result{}, ErrFenced
	}
	// The anchor is the canonical head that the manifest fence must name. Exact
	// mode requires ExpectedHead to be the current tip. Prefix mode accepts any
	// canonical record of this lineage, so canonical history may advance between
	// planning and publishing. Neither mode moves the canonical head.
	anchor := state.HistoryHead
	if l.FenceMode == LiveFenceModePrefix {
		member, err := prefix(tx, state.ID, q.ExpectedHead)
		if err != nil {
			return Result{}, err
		}
		if !member {
			return Result{}, ErrConflict
		}
		anchor = q.ExpectedHead
	} else if q.ExpectedHead != state.HistoryHead {
		return Result{}, ErrConflict
	}
	head, err := tx.LiveHead(state.ID, copy.ID, l.Kind)
	exists := err == nil
	if err != nil && !errors.Is(err, ErrMissing) {
		return Result{}, err
	}
	if !exists {
		head = LiveHead{LineageID: state.ID, CopyID: copy.ID, Kind: l.Kind}
	}
	var next LiveHead
	var items []LiveItem
	var needs []objectRef
	if l.Kind == KindProjection {
		next, items, needs, err = projectionPublish(state, copy, l, head, exists, anchor)
	} else {
		next, items, needs, err = deltaPublish(state, copy, l, head, exists, anchor)
	}
	if err != nil {
		return Result{}, err
	}
	needs = append([]objectRef{{sha: l.Object.SHA256, size: l.Object.Size, kind: manifestKind(l.Kind)}}, needs...)
	for _, ref := range needs {
		ok, err := tx.ObjectOwned(*state, copy, ref.sha, ref.size, ref.kind)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			// Missing, mis-sized, or owned by another copy: fail closed.
			return Result{}, ErrConflict
		}
	}
	shas := make([]string, 0, len(needs))
	for _, ref := range needs {
		shas = append(shas, ref.sha)
	}
	// Pins are written with the batch, so no accepted object can be deleted later.
	if err := tx.PinLive(*state, l.Kind, l.BatchID, shas); err != nil {
		return Result{}, err
	}
	if err := tx.AppendLive(state.ID, items); err != nil {
		return Result{}, err
	}
	if err := tx.PutLiveHead(next); err != nil {
		return Result{}, err
	}
	result := Result{Live: &LiveReceipt{
		Kind: l.Kind, BatchID: l.BatchID, Authority: authorityOf(l.Kind),
		Generation: next.Generation, Offset: next.Offset, Records: next.Records, Hash: next.Hash, Items: len(items),
	}}
	if err := tx.PutLiveBatch(state.ID, l.Kind, l.BatchID, Receipt{Hash: digest, Result: result}); err != nil {
		return Result{}, err
	}
	return result, nil
}

// projectionPublish checks the envelope against the projection head and the
// records it carries. Each record must continue the Runner's offset and chain.
func projectionPublish(state *State, copy Copy, l *LivePublish, head LiveHead, exists bool, anchor Head) (LiveHead, []LiveItem, []objectRef, error) {
	var m LiveProjectionManifest
	if err := decodeStrict(l.Manifest, &m); err != nil {
		return LiveHead{}, nil, nil, err
	}
	if m.Schema != LiveProjectionSchema || m.Mode != LiveProjectionMode || m.Canonical || m.Recoverable || m.BatchID != l.BatchID || m.Rebase != l.Rebase {
		return LiveHead{}, nil, nil, ErrConflict
	}
	// The file-head digest must be a real digest, as a delta's is.
	if !ValidHash(m.FileHead) {
		return LiveHead{}, nil, nil, ErrConflict
	}
	if err := checkLiveFence(state, m.Fence, anchor); err != nil {
		return LiveHead{}, nil, nil, err
	}
	start := LiveCursor{Offset: m.Start.Offset, Records: m.Start.Records, Head: m.Start.Head}
	next := LiveHead{LineageID: state.ID, CopyID: copy.ID, Kind: KindProjection, BaselineCheckpointID: head.BaselineCheckpointID}
	if m.Rebase {
		// A rebase restarts the projection at offset zero on a new generation.
		if m.Generation != head.Generation+1 || start != (LiveCursor{}) {
			return LiveHead{}, nil, nil, ErrConflict
		}
		if l.BaselineCheckpointID != "" {
			if err := checkBaseline(state, copy, l.BaselineCheckpointID, head.BaselineCheckpointID, ""); err != nil {
				return LiveHead{}, nil, nil, err
			}
		}
		next.BaselineCheckpointID = l.BaselineCheckpointID
	} else {
		if !exists || m.Generation != head.Generation || start != (LiveCursor{Offset: head.Offset, Records: head.Records, Head: head.Hash}) {
			return LiveHead{}, nil, nil, ErrConflict
		}
	}
	if len(m.Records) > MaxLiveRecords || (len(m.Records) == 0 && !m.Rebase) {
		return LiveHead{}, nil, nil, ErrConflict
	}
	cur := start
	var total int64
	items := make([]LiveItem, 0, len(m.Records))
	for _, rec := range m.Records {
		size := rec.EndOffset - rec.Offset
		if rec.Offset != cur.Offset || size <= 0 || rec.RecordID == "" || !ValidHash(rec.RawHash) {
			return LiveHead{}, nil, nil, ErrConflict
		}
		total += size
		cur = LiveCursor{Offset: rec.EndOffset, Records: cur.Records + 1, Head: liveChain(cur.Head, rec.RawHash)}
		rec := rec
		items = append(items, LiveItem{Kind: KindProjection, CopyID: copy.ID, BatchID: l.BatchID, Projection: &rec})
	}
	if len(m.Records) > 1 && total > MaxLiveRawBytes {
		return LiveHead{}, nil, nil, ErrConflict
	}
	if m.End != cur {
		return LiveHead{}, nil, nil, ErrConflict
	}
	next.Generation, next.Offset, next.Records, next.Hash = m.Generation, cur.Offset, cur.Records, cur.Head
	// Every record carries the generation, manifest digest and baseline it belongs to.
	for i := range items {
		items[i].Generation = next.Generation
		items[i].ManifestSHA256 = l.Object.SHA256
		items[i].BaselineCheckpointID = next.BaselineCheckpointID
	}
	return next, items, nil, nil
}

// deltaPublish checks a delta manifest against the delta head. The chain
// proves offsets, the baseline and batch order, but not byte equality. The Hub
// stores no native bytes, so it cannot check FromPrefix.
func deltaPublish(state *State, copy Copy, l *LivePublish, head LiveHead, exists bool, anchor Head) (LiveHead, []LiveItem, []objectRef, error) {
	var m LiveDeltaManifest
	if err := decodeStrict(l.Manifest, &m); err != nil {
		return LiveHead{}, nil, nil, err
	}
	if m.Schema != LiveDeltaSchema || m.Mode != LiveDeltaMode || m.Canonical || m.Recoverable != LiveDeltaRecoverable ||
		m.BatchID != l.BatchID || m.LineageID != state.ID || m.CopyID != copy.ID {
		return LiveHead{}, nil, nil, ErrConflict
	}
	if err := checkLiveFence(state, m.Fence, anchor); err != nil {
		return LiveHead{}, nil, nil, err
	}
	// Offsets are native byte positions and cannot be negative. The prefix digest and
	// the file-head digest must be real digests, so a delta cannot carry placeholders.
	if m.BaseOffset < 0 || m.FromOffset < 0 || m.ToOffset < m.FromOffset || m.RawSize != m.ToOffset-m.FromOffset ||
		!ValidHash(m.RawSHA256) || !ValidHash(m.ScopeSHA256) || !ValidHash(m.FromPrefix) || !ValidHash(m.FileHeadHash) ||
		m.ScopeSize < 0 || m.ScopeSize > maxLiveScope {
		return LiveHead{}, nil, nil, ErrConflict
	}
	if m.ToOffset == m.FromOffset && len(m.DependencyUpdates) == 0 {
		return LiveHead{}, nil, nil, ErrConflict
	}
	needs := []objectRef{{sha: m.ScopeSHA256, size: m.ScopeSize, kind: liveDeltaScopeKind}}
	for _, dep := range m.DependencyUpdates {
		if dep.Logical == "" || !ValidHash(dep.SHA256) || !ValidHash(dep.RawSHA256) || dep.Size < 0 {
			return LiveHead{}, nil, nil, ErrConflict
		}
		needs = append(needs, objectRef{sha: dep.SHA256, size: dep.Size, kind: liveDeltaDepKind})
	}
	next := LiveHead{LineageID: state.ID, CopyID: copy.ID, Kind: KindDelta, BaselineCheckpointID: head.BaselineCheckpointID}
	if l.Rebase {
		// A new baseline starts a generation. It must start at the native cut of the
		// named checkpoint itself, not at any offset the Runner chooses. The checkpoint
		// was verified against that cut when it was stored.
		cp, ok := state.Checkpoints[l.BaselineCheckpointID]
		if !ok || m.BaseOffset != cp.NativeCut.Offset || m.FromOffset != m.BaseOffset {
			return LiveHead{}, nil, nil, ErrConflict
		}
		if err := checkBaseline(state, copy, l.BaselineCheckpointID, head.BaselineCheckpointID, m.BaseManifest); err != nil {
			return LiveHead{}, nil, nil, err
		}
		next.Generation = head.Generation + 1
		next.Records = 1
		next.Hash = liveChain("", m.BatchID)
		next.BaseManifest = m.BaseManifest
		next.BaseOffset = m.BaseOffset
		next.BaselineCheckpointID = l.BaselineCheckpointID
		needs = append(needs, objectRef{sha: m.BaseManifest, size: -1})
	} else {
		// A later delta keeps the baseline the head was started from. It may not move
		// the baseline start, and it must continue exactly at the head offset.
		if !exists || m.BaseManifest != head.BaseManifest || m.BaseOffset != head.BaseOffset || m.FromOffset != head.Offset {
			return LiveHead{}, nil, nil, ErrConflict
		}
		next.Generation = head.Generation
		next.Records = head.Records + 1
		next.Hash = liveChain(head.Hash, m.BatchID)
		next.BaseManifest = head.BaseManifest
		next.BaseOffset = head.BaseOffset
	}
	next.Offset = m.ToOffset
	item := LiveDeltaItem{FromOffset: m.FromOffset, ToOffset: m.ToOffset, RawSHA256: m.RawSHA256, RawSize: m.RawSize, ScopeSHA256: m.ScopeSHA256, ScopeSize: m.ScopeSize, Dependencies: append([]LiveDependency(nil), m.DependencyUpdates...)}
	// Provenance: the generation, manifest and baseline this delta was accepted under.
	prov := LiveItem{Kind: KindDelta, CopyID: copy.ID, BatchID: l.BatchID, Delta: &item,
		Generation: next.Generation, ManifestSHA256: l.Object.SHA256, BaselineCheckpointID: next.BaselineCheckpointID, BaseOffset: next.BaseOffset}
	return next, []LiveItem{prov}, needs, nil
}

// LiveItems pages stored items of one kind for an authorized repository.
func (s *Service) LiveItems(ctx context.Context, caller Caller, id, kind string, after int64, limit int) (LivePage, error) {
	if !validKind(kind) || after < 0 || limit < 1 || limit > maxLivePageLimit {
		return LivePage{}, ErrConflict
	}
	var page LivePage
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		items, err := tx.LiveItems(id, kind, after, limit+1)
		if err != nil {
			return err
		}
		page = LivePage{Kind: kind, Authority: authorityOf(kind), Items: []LiveItem{}, Next: after}
		if len(items) > limit {
			page.HasMore = true
			items = items[:limit]
		}
		for _, item := range items {
			item.Authority = authorityOf(kind)
			page.Items = append(page.Items, item)
			page.Next = item.Seq
		}
		return nil
	})
	return page, err
}

// LiveSearch searches projection message text. Results are history-only and
// are never presented as canonical /history output. Delta text is not indexed.
func (s *Service) LiveSearch(ctx context.Context, caller Caller, id, query string, limit int) (LiveSearch, error) {
	if query == "" || len(query) > maxLiveQuery || !utf8.ValidString(query) || strings.ContainsAny(query, "\x00\r\n") ||
		limit < 1 || limit > maxLiveSearchLim {
		return LiveSearch{}, ErrConflict
	}
	out := LiveSearch{Query: query, Authority: AuthorityHistoryOnly, Hits: []LiveItem{}}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		hits, err := tx.SearchLive(id, query, limit)
		if err != nil {
			return err
		}
		for _, hit := range hits {
			hit.Authority = AuthorityHistoryOnly
			out.Hits = append(out.Hits, hit)
		}
		return nil
	})
	return out, err
}
