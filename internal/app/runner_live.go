package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/transport/hubclient"
)

const (
	// maxPrefixVerifyBytes bounds how much acknowledged prefix one tick rehashes.
	// Beyond it the source is not verified, so live capture stops for that source.
	maxPrefixVerifyBytes int64 = 512 << 20
	// liveTick is how often the worker looks at leases. Projection is due after
	// its own quiet period, so this only bounds reaction time.
	liveTick = livesync.DefaultProjectionQuiet
	// liveBudgetWindow is the window of the persisted upload budget.
	liveBudgetWindow = time.Hour
)

var errLiveBudget = errors.New("实时上传流量已达每小时上限，稍后重试")

// snapshotSource reads the Hub's current protocol snapshot. The control client
// implements it. Tests substitute a fake.
type snapshotSource interface {
	ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error)
}

// liveSync runs low-bandwidth uploads for leases this Runner holds. It runs on
// its own goroutine. Step only hands over the latest snapshot, so startup,
// input and shutdown never wait for these uploads.
type liveSync struct {
	dir       string
	hubURL    string
	adapters  map[string]sessions.TranscriptAdapter
	source    runner.WorkspaceSource
	snapshots snapshotSource
	protocol  *runner.ProtocolRunner
	objectDir string
	budgetMax int64
	deltaDB   livesync.Debounce
	projDB    livesync.Debounce

	// store overrides the blob uploader. Only tests set it.
	store livesync.ObjectStore

	mu      sync.Mutex
	token   string
	snap    lineage.Snapshot
	hasSnap bool
	track   map[string]*sourceTrack
	done    chan struct{}
}

// sourceTrack holds the change observations of one lineage. dirtySince is the
// first change not yet committed. It resets only after a successful commit, so
// a busy source still reaches MaxWait.
type sourceTrack struct {
	sig                      string
	deltaChanged, deltaDirty time.Time
	projChanged, projDirty   time.Time
}

// newLiveSync wires the worker to the protocol runner's capture and publish hooks.
func newLiveSync(cfg Config, p *runner.ProtocolRunner, source runner.WorkspaceSource, snapshots snapshotSource, adapters map[string]sessions.TranscriptAdapter) *liveSync {
	return &liveSync{
		dir:       filepath.Join(cfg.DataDir, "runner", "live"),
		hubURL:    cfg.HubURL,
		adapters:  adapters,
		source:    source,
		snapshots: snapshots,
		protocol:  p,
		objectDir: filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"),
		budgetMax: cfg.DeltaBytesPerHour,
		deltaDB:   livesync.NewDebounce(cfg.DeltaInterval),
		projDB:    livesync.NewDebounce(livesync.DefaultProjectionQuiet),
		track:     map[string]*sourceTrack{},
		done:      make(chan struct{}),
	}
}

// Offer records the latest snapshot. It never blocks.
func (l *liveSync) Offer(token string, snap lineage.Snapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.token, l.snap, l.hasSnap = token, snap, true
}

// Done closes when Run returns.
func (l *liveSync) Done() <-chan struct{} { return l.done }

// Run ticks until ctx ends. A failed item is logged and retried on a later tick.
func (l *liveSync) Run(ctx context.Context) {
	defer close(l.done)
	ticker := time.NewTicker(liveTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.tick(ctx)
		}
	}
}

func (l *liveSync) tick(ctx context.Context) {
	l.mu.Lock()
	token, snap, ok := l.token, l.snap, l.hasSnap
	l.mu.Unlock()
	if !ok || ctx.Err() != nil {
		return
	}
	now := time.Now()
	for _, s := range snap.States {
		if ctx.Err() != nil {
			return
		}
		if s.Lease == nil || s.Lease.Runtime != snap.Runtime {
			continue
		}
		if err := l.syncLease(ctx, now, token, snap, s); err != nil {
			log.Printf("实时上传暂停（%s）：%v", s.ID, err)
		}
	}
}

// syncLease observes one leased source, then runs whichever of projection and
// delta is due. Pending delta tasks are replayed first, with the same bytes.
func (l *liveSync) syncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	if err := os.MkdirAll(filepath.Join(l.dir, "deltas"), 0o700); err != nil {
		return err
	}
	var c lineage.Copy
	for _, v := range snap.Copies {
		if v.ID == s.Lease.CopyID {
			c = v
		}
	}
	if c.ID == "" {
		return nil
	}
	item, err := l.findSource(ctx, s.Lease.Runtime.DeviceID, c)
	if err != nil {
		return err
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return err
	}
	tr := l.trackOf(s.ID)
	sig := fmt.Sprintf("%d|%d", info.Size(), info.ModTime().UnixNano())
	if sig != tr.sig {
		tr.sig = sig
		tr.projChanged, tr.deltaChanged = now, now
		if tr.projDirty.IsZero() {
			tr.projDirty = now
		}
		if tr.deltaDirty.IsZero() {
			tr.deltaDirty = now
		}
	}
	check := l.fenceCheck(token, s.ID, fenceOf(s))
	store := l.objectStore(token, c, s.Lease.Runtime.DeviceID, item.RepoKey, s.ID)
	if err := l.replayDeltas(ctx, store, token, s); err != nil {
		return err
	}
	if l.projDB.Due(now, tr.projChanged, tr.projDirty) {
		if err := l.sendProjection(ctx, store, check, s.ID, item, info.Size()); err != nil {
			return err
		}
		tr.projDirty = time.Time{}
	}
	if l.deltaDB.Due(now, tr.deltaChanged, tr.deltaDirty) {
		if err := l.sendDelta(ctx, token, store, check, s, c, item); err != nil {
			return err
		}
		tr.deltaDirty = time.Time{}
	}
	return nil
}

func (l *liveSync) trackOf(lineageID string) *sourceTrack {
	l.mu.Lock()
	defer l.mu.Unlock()
	tr := l.track[lineageID]
	if tr == nil {
		tr = &sourceTrack{}
		l.track[lineageID] = tr
	}
	return tr
}

// findSource returns the native file that backs a copy on this Runner.
func (l *liveSync) findSource(ctx context.Context, device string, c lineage.Copy) (sessions.Session, error) {
	items, _, err := l.source.Snapshot(ctx, device)
	if err != nil {
		return sessions.Session{}, err
	}
	for _, item := range items {
		home, _ := filepath.EvalSymlinks(item.Home)
		if item.Key == c.NativeKey && home == c.HomeID {
			return item, nil
		}
	}
	return sessions.Session{}, errors.New("原生会话文件不可用")
}

func fenceOf(s lineage.State) livesync.Fence {
	return livesync.Fence{
		LeaseID:           s.Lease.Claim.LeaseID,
		ClaimEpoch:        s.Lease.Claim.Epoch,
		RuntimeGeneration: s.Lease.Runtime.Generation,
		HeadRecords:       s.HistoryHead.Records,
		HeadHash:          s.HistoryHead.Hash,
	}
}

// fenceCheck re-reads the Hub before each upload. Work planned under an older
// lease, epoch or runtime generation is refused, and so is a head that moved
// backwards.
func (l *liveSync) fenceCheck(token, lineageID string, planned livesync.Fence) func(context.Context) error {
	return func(ctx context.Context) error {
		snap, err := l.snapshots.ProtocolSnapshot(ctx, token)
		if err != nil {
			return err
		}
		for _, s := range snap.States {
			if s.ID == lineageID {
				if s.Lease == nil {
					return livesync.ErrFenceChanged
				}
				return livesync.CheckFence(planned, fenceOf(s))
			}
		}
		return livesync.ErrFenceChanged
	}
}

// objectStore charges every upload attempt to the persisted hourly budget, so
// retries and baseline objects count too.
func (l *liveSync) objectStore(token string, c lineage.Copy, device, project, lineageID string) livesync.ObjectStore {
	inner := l.store
	if inner == nil {
		inner = &liveBlobStore{client: &hubclient.BlobClient{HubURL: l.hubURL, Token: token, LineageID: lineageID, CopyID: c.ID, Project: project}, sessionKey: "device:" + device + ":" + c.NativeKey}
	}
	return &budgetedStore{inner: inner, budget: l.budget(), max: l.budgetMax}
}

func (l *liveSync) budget() livesync.BudgetStore {
	return livesync.BudgetStore{Path: filepath.Join(l.dir, "budget.json")}
}

type budgetedStore struct {
	inner  livesync.ObjectStore
	budget livesync.BudgetStore
	max    int64
}

func (b *budgetedStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	ok, err := b.budget.Reserve(time.Now(), info.Size(), b.max, liveBudgetWindow)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errLiveBudget
	}
	return b.inner.PutFile(ctx, kind, path)
}

type liveBlobStore struct {
	client     *hubclient.BlobClient
	sessionKey string
}

func (b *liveBlobStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	return b.client.Upload(ctx, path, hubclient.BlobMeta{Project: b.client.Project, SessionKey: b.sessionKey, Kind: kind})
}

// sendProjection plans, persists and sends one envelope. A pending envelope from
// an earlier attempt is replayed byte for byte.
func (l *liveSync) sendProjection(ctx context.Context, store livesync.ObjectStore, check func(context.Context) error, sourceKey string, item sessions.Session, size int64) error {
	ps := livesync.ProjectionStore{Dir: l.dir}
	state, err := ps.LoadState(sourceKey)
	if err != nil {
		return err
	}
	batch, path, ok, err := ps.LoadPending(sourceKey)
	if err != nil {
		return err
	}
	if !ok {
		adapter := l.adapters[item.Agent]
		if adapter == nil {
			return fmt.Errorf("缺少 %s 适配器", item.Agent)
		}
		batch, err = l.planProjection(ctx, adapter, item, state, size)
		if err != nil {
			return err
		}
		if batch.Empty() {
			return nil
		}
		if path, err = ps.SavePending(batch); err != nil {
			return err
		}
	}
	_, err = livesync.SendProjection(ctx, store, check, ps, state, batch, path)
	return err
}

// planProjection reads complete records from the acknowledged position. When the
// source was rewritten, it restarts from offset 0 as the planner requires.
func (l *liveSync) planProjection(ctx context.Context, adapter sessions.TranscriptAdapter, item sessions.Session, state livesync.ProjectionState, size int64) (livesync.ProjectionBatch, error) {
	lim := livesync.ReadLimits{MaxRecords: livesync.MaxProjectionRecords, MaxBytes: livesync.MaxProjectionBytes, HeadBytes: 1 << 20}
	decode := func(head []byte) []sessions.Message {
		msgs, _ := adapter.Decode(head)
		return msgs
	}
	head, err := sessionfs.ReadIncrementalLines(item.File, size)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	recs, err := livesync.ReadRawRecords(ctx, item.File, state.Offset, lim, decode)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	batch, err := livesync.PlanProjection(state, head.FileHeadHash, size, recs, redact.Text)
	if errors.Is(err, livesync.ErrNeedFullRead) {
		recs, err = livesync.ReadRawRecords(ctx, item.File, 0, lim, decode)
		if err != nil {
			return livesync.ProjectionBatch{}, err
		}
		return livesync.PlanProjection(state, head.FileHeadHash, size, recs, redact.Text)
	}
	return batch, err
}

// replayDeltas uploads and commits every pending delta of this lineage. A task
// bound to an older lease, epoch, head or cursor is discarded, never replayed.
func (l *liveSync) replayDeltas(ctx context.Context, store livesync.ObjectStore, token string, s lineage.State) error {
	ts := livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}
	ls := livesync.LedgerStore{Dir: l.dir}
	tasks, err := ts.Load()
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.SourceKey != s.ID {
			continue
		}
		fence := l.fenceCheck(token, s.ID, task.Manifest.Fence)
		task, err = livesync.ExecuteDelta(ctx, store, fence, ts, task)
		if err != nil {
			if errors.Is(err, livesync.ErrFenceChanged) || errors.Is(err, livesync.ErrHeadRegressed) {
				_ = ts.Remove(task)
			}
			return err
		}
		ledger, ok, err := ls.Load(s.ID)
		if err != nil || !ok {
			return errors.Join(err, errors.New("增量游标缺失"))
		}
		if _, err := livesync.CommitDelta(ts, ls, s.ID, ledger, task); err != nil {
			if errors.Is(err, livesync.ErrLedgerMismatch) {
				_ = ts.Remove(task)
			}
			return err
		}
	}
	return nil
}

// sendDelta plans one byte-range delta from the acknowledged cursor. A changed
// baseline captures a full checkpoint, which is the only full upload here.
func (l *liveSync) sendDelta(ctx context.Context, token string, store livesync.ObjectStore, check func(context.Context) error, s lineage.State, c lineage.Copy, item sessions.Session) error {
	ts := livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}
	ls := livesync.LedgerStore{Dir: l.dir}
	if err := os.MkdirAll(ts.Dir, 0o700); err != nil {
		return err
	}
	ledger, ok, err := ls.Load(s.ID)
	if err != nil {
		return err
	}
	if !ok {
		return l.captureBaseline(ctx, token, s, c, item)
	}
	in, err := l.deltaInput(ctx, item, ledger)
	if err != nil {
		return err
	}
	dec := livesync.PlanDelta(ledger, in)
	switch dec.Kind {
	case livesync.DecisionNone:
		return nil
	case livesync.DecisionBlocked:
		return fmt.Errorf("原生源不支持增量（%s），游标保持不变", dec.Reason)
	case livesync.DecisionBaseline:
		log.Printf("实时增量转为新基线（%s）：%s", dec.Reason, s.ID)
		return l.captureBaseline(ctx, token, s, c, item)
	}
	scope, to, err := livesync.ReadScope(ctx, item.File, dec.From, livesync.MaxScopeBytes)
	if err != nil {
		return err
	}
	if len(scope) == 0 {
		return nil
	}
	dec.To = to
	m, err := livesync.NewDeltaManifest(ledger, dec, scope, fenceOf(s), s.ID, c.ID)
	if err != nil {
		return err
	}
	task, err := livesync.NewDeltaTask(ts.Dir, s.ID, m, scope)
	if err != nil {
		return err
	}
	if err := ts.Save(task); err != nil {
		return err
	}
	task, err = livesync.ExecuteDelta(ctx, store, check, ts, task)
	if err != nil {
		return err
	}
	_, err = livesync.CommitDelta(ts, ls, s.ID, ledger, task)
	return err
}

// deltaInput describes the native source now. The prefix digest is recomputed
// over the acknowledged bytes, so a same-size rewrite in the middle is detected.
func (l *liveSync) deltaInput(ctx context.Context, item sessions.Session, ledger livesync.Ledger) (livesync.DeltaInput, error) {
	info, err := os.Stat(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	head, err := sessionfs.ReadIncrementalLines(item.File, info.Size())
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	historyBase, err := historyBaseOf(item.File, item.Agent)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	compressed, err := isCompressed(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	var missing []string
	for _, dep := range ledger.Baseline.Dependencies {
		if _, err := os.Stat(filepath.Join(l.objectDir, dep)); err != nil {
			missing = append(missing, dep)
		}
	}
	prefix := ""
	if ledger.Offset <= info.Size() {
		prefix, _, err = livesync.PrefixDigest(ctx, item.File, ledger.Offset, maxPrefixVerifyBytes)
		if err != nil {
			return livesync.DeltaInput{}, fmt.Errorf("已确认前缀无法校验：%w", err)
		}
	}
	return livesync.DeltaInput{
		FileHeadHash: head.FileHeadHash, Identity: identity, Size: info.Size(),
		HistoryBase: historyBase, PrefixSHA256: prefix, Compressed: compressed,
		MissingDependencies: missing,
	}, nil
}

func isCompressed(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 16)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return livesync.LooksCompressed(head[:n]), nil
}

// captureBaseline freezes a full native checkpoint, publishes it, and records a
// ledger at its cut. The publish is charged to the budget first. The cursor
// starts at the frozen cut, and its prefix digest comes from the frozen bytes.
func (l *liveSync) captureBaseline(ctx context.Context, token string, s lineage.State, c lineage.Copy, item sessions.Session) error {
	r := runner.ProtocolReceipt{LineageID: s.ID, Copy: c, Claim: s.Lease.Claim, Run: lineage.Run{ID: s.Lease.RunID, Runtime: s.Lease.Runtime, CopyID: c.ID}}
	cp, err := l.protocol.Capture(ctx, r, "live")
	if err != nil {
		return err
	}
	r.Checkpoint = &cp
	raw, err := os.ReadFile(filepath.Join(l.objectDir, cp.Manifest))
	if err != nil {
		return err
	}
	engine := agents.StateEngine()
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	adapter, ok := engine.For(manifest.Agent)
	if !ok {
		return fmt.Errorf("缺少 %s 适配器", manifest.Agent)
	}
	var frozen string
	var deps []string
	var total int64 = int64(len(raw))
	for _, f := range manifest.Files {
		if info, err := os.Stat(filepath.Join(l.objectDir, f.SHA256)); err == nil {
			total += info.Size()
		}
		if f.Kind == adapter.MainKind() {
			frozen = filepath.Join(l.objectDir, f.SHA256)
		} else {
			deps = append(deps, f.SHA256)
		}
	}
	if frozen == "" {
		return fmt.Errorf("基线缺少主会话文件")
	}
	ok, err = l.budget().Reserve(time.Now(), total, l.budgetMax, liveBudgetWindow)
	if err != nil {
		return err
	}
	if !ok {
		return errLiveBudget
	}
	if err := l.protocol.Publish(ctx, token, r); err != nil {
		return err
	}
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		return err
	}
	head, err := sessionfs.ReadIncrementalLines(frozen, cp.NativeCut.Offset)
	if err != nil {
		return err
	}
	historyBase, err := historyBaseOf(frozen, item.Agent)
	if err != nil {
		return err
	}
	prefix, hasher, err := livesync.PrefixDigest(ctx, frozen, cp.NativeCut.Offset, maxPrefixVerifyBytes)
	if err != nil {
		return err
	}
	ledger := livesync.Ledger{
		SourceKey: s.ID,
		Baseline: livesync.Baseline{
			ManifestSHA256: cp.Manifest, FileHeadHash: head.FileHeadHash, Identity: identity,
			Offset: cp.NativeCut.Offset, HistoryBase: historyBase, Dependencies: deps,
		},
		Offset: cp.NativeCut.Offset, PrefixSHA256: prefix, Hasher: hasher,
	}
	return livesync.LedgerStore{Dir: l.dir}.Save(s.ID, ledger)
}

// historyBaseOf returns the canonical JSON of a Codex rollout's history_base, or
// "" for other Agents and for rollouts without one. A change forces a new baseline.
func historyBaseOf(path, agent string) (string, error) {
	if agent != "codex" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	line, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", err
	}
	for i, b := range line {
		if b == '\n' {
			line = line[:i]
			break
		}
	}
	var meta struct {
		Payload struct {
			HistoryBase json.RawMessage `json:"history_base"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(line, &meta); err != nil {
		return "", fmt.Errorf("Codex 首行无法解析：%w", err)
	}
	if len(meta.Payload.HistoryBase) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, meta.Payload.HistoryBase); err != nil {
		return "", err
	}
	return buf.String(), nil
}
