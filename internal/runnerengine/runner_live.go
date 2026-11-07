package runnerengine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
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
	// maxPrefixVerifyBytes bounds one acknowledged-prefix rehash.
	maxPrefixVerifyBytes int64 = 512 << 20
	// maxCompanionBytes bounds one companion file uploaded by a delta.
	maxCompanionBytes int64 = 64 << 20
	// maxDependencyUpdatesPerDelta bounds the companion updates in one delta manifest.
	maxDependencyUpdatesPerDelta = 256
	// liveTick is how often the worker looks at leases. Projection is due after
	// its own quiet period, so this only bounds reaction time.
	liveTick = livesync.DefaultProjectionQuiet
	// liveBudgetWindow is the window of the persisted upload budget.
	liveBudgetWindow = time.Hour
)

var (
	ErrLiveBudget = errors.New("实时上传流量已达每小时上限，稍后重试")
	// ErrNeedBaseline means live capture needs a full checkpoint baseline that the
	// operator has not authorised automatically.
	ErrNeedBaseline = errors.New("需要完整基线：请手动保存完整检查点，或启动时设置 --live-bootstrap 允许自动建立")
)

// snapshotSource reads the Hub's current protocol snapshot. The control client
// implements it. Tests substitute a fake.
type snapshotSource interface {
	ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error)
}

// livePublisher sends one live.publish request and returns its receipt. Only a
// receipt makes an uploaded batch count as published.
type livePublisher interface {
	ProtocolLivePublish(ctx context.Context, token string, q lineage.Request) (lineage.LiveReceipt, error)
}

// Hub is the Hub surface the live worker needs. The control client has both.
type Hub interface {
	snapshotSource
	livePublisher
}

// LiveSync runs low-bandwidth uploads for leases this Runner holds. It runs on
// its own goroutine. Step only hands over the latest snapshot, so startup,
// input and shutdown never wait for these uploads.
type LiveSync struct {
	dir string
	// transcriptReads counts native transcript reads started by a tick. Tests read it
	// to prove that an idle tick does not read the source at all.
	transcriptReads atomic.Int64
	// scanCache holds, per native file, the cut of the last transcript read and the
	// canonical head at that cut. The next read extends from there.
	scanCache map[string]canonicalScanCache
	// scanHook is a test seam, run between the prefix proof and the parse of a transcript read.
	scanHook  func()
	hubURL    string
	adapters  map[string]sessions.TranscriptAdapter
	engine    *agentstate.Engine
	source    runner.WorkspaceSource
	snapshots snapshotSource
	publisher livePublisher
	protocol  *runner.ProtocolRunner
	objectDir string
	budgetMax int64
	bootstrap bool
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

	// lastPause holds, per lineage, the pause reason already logged. A tick that repeats
	// the same reason stays quiet so a persistent condition does not bury the log.
	lastPause   map[string]string
	lastPauseMu sync.Mutex
}

// sourceTrack holds the change observations of one lineage. dirty times reset
// only after a successful commit, so a busy source still reaches MaxWait.
type sourceTrack struct {
	sig                      string
	deltaChanged, deltaDirty time.Time
	projChanged, projDirty   time.Time
	// deltaMore and projMore report that the last pass left work for the next tick:
	// a truncated scope, chunked dependencies, or a partial projection batch.
	deltaMore, projMore bool
	// Dependency discovery is independent of the main transcript signature.
	// Its low-frequency metadata-only sample never wakes projection/canonical.
	dependencyNext        time.Time
	dependencyFingerprint string
	dependencySampled     bool
}

// NewLiveSync wires the worker to the protocol runner's capture and publish hooks.
func NewLiveSync(cfg Options, p *runner.ProtocolRunner, source runner.WorkspaceSource, hub Hub, adapters map[string]sessions.TranscriptAdapter) *LiveSync {
	engine := cfg.State
	if engine == nil {
		engine = agents.StateEngine()
	}
	return &LiveSync{
		dir:       filepath.Join(cfg.DataDir, "runner", "live"),
		hubURL:    cfg.HubURL,
		adapters:  adapters,
		engine:    engine,
		source:    source,
		snapshots: hub,
		publisher: hub,
		protocol:  p,
		objectDir: filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"),
		budgetMax: cfg.DeltaBytesPerHour,
		bootstrap: cfg.LiveBootstrap,
		deltaDB:   livesync.NewDebounce(cfg.DeltaInterval),
		projDB:    livesync.NewDebounce(livesync.DefaultProjectionQuiet),
		track:     map[string]*sourceTrack{},
		done:      make(chan struct{}),
	}
}

// Offer records the latest snapshot. It never blocks.
func (l *LiveSync) Offer(token string, snap lineage.Snapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.token, l.snap, l.hasSnap = token, snap, true
}

// Done closes when Run returns.
func (l *LiveSync) Done() <-chan struct{} { return l.done }

// Run ticks until ctx ends. A failed item is logged and retried on a later tick.
func (l *LiveSync) Run(ctx context.Context) {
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

func (l *LiveSync) tick(ctx context.Context) {
	_ = l.tickAt(ctx, time.Now())
}

// TickOnce runs one live pass at an explicit time. Callers that drive the
// worker deterministically advance the debounce clock without its ticker.
func (l *LiveSync) TickOnce(ctx context.Context, now time.Time) error {
	return l.tickAt(ctx, now)
}

// Dir is the worker's durable state directory. Tests inspect ledgers and tasks
// through it; production never needs the path.
// Dir is the worker's durable state directory.
func (l *LiveSync) Dir() string { return l.dir }

// SetBootstrap enables or disables automatic baseline bootstrap at runtime.
// Options sets the initial value.
func (l *LiveSync) SetBootstrap(v bool) { l.bootstrap = v }

// SyncLease runs one lease pass at an explicit time for callers that drive a
// specific Hub state instead of waiting for the worker ticker.
func (l *LiveSync) SyncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	return l.syncLease(ctx, now, token, snap, s)
}

func (l *LiveSync) tickAt(ctx context.Context, now time.Time) error {
	l.mu.Lock()
	token, snap, ok := l.token, l.snap, l.hasSnap
	l.mu.Unlock()
	if !ok || ctx.Err() != nil {
		return nil
	}
	var first error
	for _, s := range snap.States {
		if ctx.Err() != nil {
			return first
		}
		if s.Lease == nil || s.Lease.Runtime != snap.Runtime {
			continue
		}
		// syncLease records deduplicated per-channel diagnostics. Idle success is
		// not recovery, and delta baseline errors do not pause projection.
		if err := l.syncLease(ctx, now, token, snap, s); err != nil {
			if first == nil {
				first = err
			}
			var sourceErr *liveSourceError
			if errors.As(err, &sourceErr) {
				log.Printf("live source unavailable (%s): %v", s.ID, sourceErr)
			}
		}
		reportCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		l.reportDiagnostic(reportCtx, now, token, s)
		cancel()
	}
	return first
}

// logPause prints a pause reason once per change. The same reason on later ticks is
// already on record, so repeating it every tick would only bury other lines.
func (l *LiveSync) logPause(id string, err error) {
	reason := err.Error()
	l.lastPauseMu.Lock()
	if l.lastPause == nil {
		l.lastPause = map[string]string{}
	}
	already := l.lastPause[id] == reason
	l.lastPause[id] = reason
	l.lastPauseMu.Unlock()
	if !already {
		log.Printf("实时上传暂停（%s）：%v", id, err)
	}
}

// logResume reports that a previously paused lineage is uploading again.
func (l *LiveSync) logResume(id string) {
	l.lastPauseMu.Lock()
	_, paused := l.lastPause[id]
	delete(l.lastPause, id)
	l.lastPauseMu.Unlock()
	if paused {
		log.Printf("实时上传已恢复（%s）", id)
	}
}

// syncLease observes one leased source, then runs whichever of projection and
// delta is due. Pending delta tasks are replayed first, with the same bytes.
func (l *LiveSync) syncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	if err := os.MkdirAll(filepath.Join(l.dir, "deltas"), 0o700); err != nil {
		return &liveSourceError{err}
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
		return &liveSourceError{err}
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return &liveSourceError{err}
	}
	beforeP, beforeD, diagnosticErr := l.channelSnapshot(s.ID, info.Size())
	if diagnosticErr != nil {
		log.Printf("live diagnostic initial cursor read failed (%s): %v", s.ID, diagnosticErr)
	}
	var projectionErr, deltaErr error
	defer func() {
		if diagnosticErr == nil {
			l.recordLiveStatus(s.ID, now, info.Size(), beforeP, beforeD, projectionErr, deltaErr)
		}
	}()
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
	dependencyErr := l.pollDependencies(ctx, now, item, s.ID, tr)
	if err := ctx.Err(); err != nil {
		return err
	}
	store := l.objectStore(token, c, s.Lease.Runtime.DeviceID, item.RepoKey, s.ID)
	// Delta and projection are independent streams. Each failure is collected and
	// the other stream still runs. A pending delta that did not finish blocks a new
	// delta plan, because the plan would start at the same cursor. Projection is not
	// blocked by it. Delta runs before projection, so a baseline it captures is
	// available to a projection rebase in the same call.
	var errs []error
	if dependencyErr != nil {
		deltaErr = dependencyErr
		errs = append(errs, dependencyErr)
	}
	replayErr := l.replayDeltas(ctx, store, token, s, item.File)
	if replayErr != nil {
		deltaErr = replayErr
		errs = append(errs, replayErr)
	}
	if replayErr == nil && l.deltaDB.Due(now, tr.deltaChanged, tr.deltaDirty) {
		// Held-back canonical bodies go out on the same budgeted schedule as deltas.
		err := l.flushCanonical(ctx, token, s.Lease.Runtime, s, c, item)
		if err == nil {
			err = l.sendDelta(ctx, token, store, s, c, item)
		}
		if err != nil {
			deltaErr = err
			errs = append(errs, err)
		} else {
			tr.deltaDirty = time.Time{}
			// Nothing left to send clears the change time too. Otherwise Due stays true on
			// every idle tick and each tick re-enters the pass. A pass that left work keeps
			// its change time, so the next tick continues it.
			if !tr.deltaMore {
				tr.deltaChanged = time.Time{}
			}
		}
	}
	if l.projDB.Due(now, tr.projChanged, tr.projDirty) {
		tr.projMore = false
		if err := l.sendProjection(ctx, store, token, s, c, item, info.Size()); err != nil {
			projectionErr = err
			errs = append(errs, err)
		} else {
			tr.projDirty = time.Time{}
			if !tr.projMore {
				tr.projChanged = time.Time{}
			}
		}
	}
	return errors.Join(errs...)
}

// currentLease reads this lineage from the Hub now. A live request carries the
// canonical head and the lease the Hub compares it with. A snapshot from earlier
// in the tick is stale once a canonical flush has moved the head, so the request
// is built from this read. A lease that is no longer this Runner's is refused.
func (l *LiveSync) currentLease(ctx context.Context, token string, s lineage.State, c lineage.Copy) (lineage.State, error) {
	snap, err := l.snapshots.ProtocolSnapshot(ctx, token)
	if err != nil {
		return lineage.State{}, err
	}
	for _, cur := range snap.States {
		if cur.ID != s.ID {
			continue
		}
		if cur.Lease == nil || cur.Lease.Runtime != s.Lease.Runtime || cur.Lease.CopyID != c.ID || cur.Lease.Claim != s.Lease.Claim {
			return lineage.State{}, livesync.ErrFenceChanged
		}
		return cur, nil
	}
	return lineage.State{}, livesync.ErrFenceChanged
}

// refused reports whether the Hub or the fence rejected a planned batch for
// good. Its pending state is then discarded, and the next plan starts from the
// local cursor. A transient error keeps the state, so the same request is sent.
func refused(err error) bool {
	return errors.Is(err, livesync.ErrFenceChanged) || errors.Is(err, livesync.ErrHeadRegressed) ||
		errors.Is(err, lineage.ErrConflict) || errors.Is(err, lineage.ErrFenced)
}

// publishFunc sends a persisted live.publish request through the Hub client.
// The request body is charged to the hourly budget, like each upload attempt. A
// receipt for another batch or kind is not an acknowledgement.
func (l *LiveSync) publishFunc(token string) livesync.PublishFunc {
	return func(ctx context.Context, q lineage.Request) error {
		if q.Live == nil {
			return lineage.ErrLiveReceipt
		}
		// Charge the whole JSON request body, not just the manifest. Base64 and JSON
		// escaping make the body larger than the manifest bytes.
		wire, err := json.Marshal(q)
		if err != nil {
			return err
		}
		if err := l.chargeLive(int64(len(wire))); err != nil {
			return err
		}
		rec, err := l.publisher.ProtocolLivePublish(ctx, token, q)
		if err != nil {
			// A Hub refusal (lineage.ErrConflict, ErrFenced) passes through and the
			// caller discards the batch. Anything else keeps it for a replay.
			return err
		}
		return checkReceipt(q.Live, rec)
	}
}

// checkReceipt accepts a receipt only when it names this batch and carries the
// authority the Runner sent. Projection is history-only, and delta is partial.
// Neither may claim canonical history or recoverability. A mismatch wraps
// lineage.ErrLiveReceipt, which is transient: the batch is replayed, not discarded.
func checkReceipt(l *lineage.LivePublish, rec lineage.LiveReceipt) error {
	want := lineage.AuthorityHistoryOnly
	if l.Kind == lineage.KindDelta {
		want = lineage.AuthorityPartial
	}
	if rec.BatchID != l.BatchID || rec.Kind != l.Kind {
		return fmt.Errorf("%w：批次或类型不符（%s/%s）", lineage.ErrLiveReceipt, rec.Kind, rec.BatchID)
	}
	if rec.Authority != want || rec.Canonical || rec.Recoverable {
		return fmt.Errorf("%w：权限不符（authority=%q canonical=%t recoverable=%t）", lineage.ErrLiveReceipt, rec.Authority, rec.Canonical, rec.Recoverable)
	}
	return nil
}

// liveRequest builds the live.publish request for one uploaded manifest. It
// carries the lease, copy, run and expected canonical head that the Hub checks.
// The request is persisted before the first upload and replayed unchanged.
func liveRequest(s lineage.State, c lineage.Copy, kind, batchID string, manifest []byte, rebase bool, baseline string) lineage.Request {
	return lineage.Request{
		Version: lineage.Version, Action: "live.publish", RequestID: newRequestID(), LineageID: s.ID,
		Runtime: s.Lease.Runtime, Copy: c, Claim: s.Lease.Claim, RunID: s.Lease.RunID, ExpectedHead: s.HistoryHead,
		Live: lineage.NewLivePublish(kind, batchID, manifest, rebase, baseline),
	}
}

// newRequestID returns a random request ID for one persisted request.
func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// baselineCheckpoint returns the checkpoint of this source's baseline. A live
// rebase must name a checkpoint the Hub stored for this copy. Without one, nothing
// is uploaded and the caller waits for a baseline.
func (l *LiveSync) baselineCheckpoint(sourceKey string) (string, error) {
	ledger, ok, err := livesync.LedgerStore{Dir: l.dir}.Load(sourceKey)
	if err != nil {
		return "", err
	}
	if !ok || ledger.Baseline.CheckpointID == "" {
		return "", ErrNeedBaseline
	}
	return ledger.Baseline.CheckpointID, nil
}

// flushCanonical sends the canonical tail that the Step path held back. Each
// batch is charged to the persisted hourly budget before it leaves. The plan
// (lease, epoch, runtime generation, heads and batch ID) is written before each
// send, so a replay can be checked against the authority it belongs to.
func (l *LiveSync) flushCanonical(ctx context.Context, token string, runtime lineage.Runtime, s lineage.State, c lineage.Copy, item sessions.Session) error {
	// The budget and the persisted request both live here, so the directory must exist.
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	scan, err := l.readCanonicalScan(ctx, item, s.HistoryHead)
	if err != nil {
		return err
	}
	charge := l.chargeLive
	st := s
	if err := l.replayCanonical(ctx, token, runtime, &st); err != nil {
		return err
	}
	hooks := &runner.CanonicalHooks{
		MaxRequestBytes: min(l.budgetMax, maxLiveRequestBytes),
		Plan:            func(q lineage.Request) error { return l.saveCanonicalTask(s.ID, q) },
		Acked:           func(lineage.Request) error { return os.Remove(l.canonicalTaskPath(s.ID)) },
	}
	err = l.protocol.FlushCanonical(ctx, token, runtime, &st, c, scan, charge, hooks)
	var limit *runner.CanonicalRequestLimitError
	if errors.As(err, &limit) && limit.Limit == l.budgetMax {
		return &livesync.BudgetCapacityError{Requested: limit.Size, Limit: limit.Limit}
	}
	return err
}

// replayCanonical resends the persisted request byte for byte, with its batch
// ID, expectedHead and lease. A request whose authority no longer matches the
// current lease is discarded, never replayed under the new lease.
func (l *LiveSync) replayCanonical(ctx context.Context, token string, runtime lineage.Runtime, s *lineage.State) error {
	path := l.canonicalTaskPath(s.ID)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var q lineage.Request
	if err := json.Unmarshal(raw, &q); err != nil {
		return fmt.Errorf("规范正文任务损坏：%w", err)
	}
	if s.Lease == nil || s.Lease.Claim != q.Claim || runtime != q.Runtime || s.Lease.CopyID != q.Copy.ID {
		return os.Remove(path)
	}
	// Every resend is outgoing traffic and is charged. The persisted file is the exact
	// JSON body that will be sent. A refused charge keeps the task for a later tick.
	if err := l.chargeLive(int64(len(raw))); err != nil {
		return err
	}
	res, err := l.protocol.Transport.ProtocolAction(ctx, token, q)
	if errors.Is(err, lineage.ErrConflict) {
		// The head moved on without this batch. The task no longer describes the chain.
		return os.Remove(path)
	}
	if err != nil {
		return err
	}
	if res.State != nil {
		*s = *res.State
	}
	return os.Remove(path)
}

// canonicalTaskPath is the one durable request of a lineage. Only one batch is
// in flight per lineage, so one file per lineage is enough.
func (l *LiveSync) canonicalTaskPath(lineageID string) string {
	sum := sha256.Sum256([]byte(lineageID))
	return filepath.Join(l.dir, "canonical", hex.EncodeToString(sum[:])+".task.json")
}

// saveCanonicalTask persists the full request, record lines included, before it
// is sent. The local native file already holds these bytes, so the file is written
// with private permissions and never leaves the Runner except through the Hub
// protocol. The lines must stay exact, because the chain hash covers them.
func (l *LiveSync) saveCanonicalTask(lineageID string, q lineage.Request) error {
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(l.dir, "canonical"), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(l.canonicalTaskPath(lineageID), raw)
}

func (l *LiveSync) trackOf(lineageID string) *sourceTrack {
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
func (l *LiveSync) findSource(ctx context.Context, device string, c lineage.Copy) (sessions.Session, error) {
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
func (l *LiveSync) fenceCheck(token, lineageID string, planned livesync.Fence) func(context.Context) error {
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
// retries and dependency objects count too.
func (l *LiveSync) objectStore(token string, c lineage.Copy, device, project, lineageID string) livesync.ObjectStore {
	charge := func(n int64) error {
		ok, err := l.budget().Reserve(time.Now(), n, l.budgetMax, liveBudgetWindow)
		if err != nil {
			return err
		}
		if !ok {
			return ErrLiveBudget
		}
		return nil
	}
	if l.store != nil {
		// Test-only in-memory CAS: charge the whole file once per upload attempt.
		return &budgetedStore{inner: l.store, charge: charge}
	}
	// Real uploads charge the bytes the BlobClient actually sends, including each
	// retry. A dedupe hit sends no parts and costs nothing.
	return &LiveBlobStore{Client: &hubclient.BlobClient{HubURL: l.hubURL, Token: token, LineageID: lineageID, CopyID: c.ID, Project: project, OnSend: charge}, SessionKey: "device:" + device + ":" + c.NativeKey, Capacity: l.budgetMax}
}

func (l *LiveSync) budget() livesync.BudgetStore {
	return livesync.BudgetStore{Path: filepath.Join(l.dir, "budget.json")}
}

type budgetedStore struct {
	inner  livesync.ObjectStore
	charge func(int64) error
}

func (b *budgetedStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if err := b.charge(info.Size()); err != nil {
		return "", err
	}
	return b.inner.PutFile(ctx, kind, path)
}

// LiveBlobStore is the budgeted blob uploader used by the live worker.
type LiveBlobStore struct {
	Client     *hubclient.BlobClient
	SessionKey string
	Capacity   int64
}

func (b *LiveBlobStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("实时上传对象不是普通文件")
	}
	meta, err := b.PlanMeta(kind, info.Size())
	var capacityError *livesync.BudgetCapacityError
	if errors.As(err, &capacityError) {
		// A completed CAS object needs only init. Probe with a legal minimum
		// part hint when even one new part would not fit; a non-dedupe response
		// still has to pass the actual-state capacity hook below.
		meta, err = b.DedupeProbeMeta(kind, info.Size())
	}
	if err != nil {
		return "", err
	}
	client := *b.Client
	previousPlan := client.OnUploadPlan
	client.OnUploadPlan = func(initBytes, maxUnsent int64) error {
		required := initBytes + maxUnsent + 2
		if required > b.Capacity {
			return &livesync.BudgetCapacityError{Requested: required, Limit: b.Capacity}
		}
		if previousPlan != nil {
			return previousPlan(initBytes, maxUnsent)
		}
		return nil
	}
	return client.Upload(ctx, path, meta)
}

// sendProjection plans, persists and sends one envelope. A pending envelope is
// replayed byte for byte, but only under the fence it was planned with. If that
// authority is gone, the envelope is discarded and never sent under new authority.
func (l *LiveSync) sendProjection(ctx context.Context, store livesync.ObjectStore, token string, s lineage.State, c lineage.Copy, item sessions.Session, size int64) error {
	ps := livesync.ProjectionStore{Dir: l.dir}
	sourceKey := s.ID
	state, err := ps.LoadState(sourceKey)
	if err != nil {
		return err
	}
	batch, path, ok, err := ps.LoadPending(sourceKey)
	if err != nil {
		return err
	}
	if ok {
		q, saved, err := ps.LoadPublish(sourceKey)
		if err != nil {
			return err
		}
		if !saved {
			// The request is written before the envelope, so this means the store was
			// damaged. Nothing was published under it, so the envelope is discarded.
			_ = ps.ClearPending(sourceKey)
			return fmt.Errorf("待发布投影请求缺失，已丢弃待确认信封")
		}
		check := l.fenceCheck(token, sourceKey, batch.Fence)
		if err := check(ctx); err != nil {
			if refused(err) {
				_ = ps.ClearPending(sourceKey)
			}
			return err
		}
		_, err = livesync.SendProjection(ctx, store, check, l.publishFunc(token), ps, state, batch, path, q)
		if refused(err) {
			_ = ps.ClearPending(sourceKey)
		}
		if err == nil {
			// A sent batch may leave records behind. The next tick plans again and sends
			// nothing if there are none.
			l.trackOf(sourceKey).projMore = true
		}
		return err
	}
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
	cur, err := l.currentLease(ctx, token, s, c)
	if err != nil {
		return err
	}
	// Fit only NEW work, after the complete identity/prefix/fence stamp. The
	// immutable pending branch above never reshapes a previously sent request.
	batch, q, err := l.fitProjectionRequest(ctx, store, cur, c, item, state, batch, size)
	if err != nil {
		return err
	}
	// The request is saved first, so a pending envelope always has its request.
	if err := ps.SavePublish(sourceKey, q); err != nil {
		return err
	}
	if path, err = ps.SavePending(batch); err != nil {
		return err
	}
	_, err = livesync.SendProjection(ctx, store, l.fenceCheck(token, sourceKey, batch.Fence), l.publishFunc(token), ps, state, batch, path, q)
	if refused(err) {
		_ = ps.ClearPending(sourceKey)
	}
	if err == nil {
		l.trackOf(sourceKey).projMore = true
	}
	return err
}

// planProjection reads complete records from the acknowledged position. When the
// source was rewritten, it restarts from offset 0 as the planner requires.
func (l *LiveSync) planProjection(ctx context.Context, adapter sessions.TranscriptAdapter, item sessions.Session, state livesync.ProjectionState, size int64) (livesync.ProjectionBatch, error) {
	lim := livesync.ReadLimits{MaxRecords: livesync.MaxProjectionRecords, MaxBytes: livesync.MaxProjectionBytes, HeadBytes: 1 << 20}
	decode := func(head []byte) []sessions.Message {
		msgs, _ := adapter.Decode(head)
		return msgs
	}
	head, err := sessionfs.ReadIncrementalLines(item.File, size)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	// Identity is checked before anything is read. A position that no longer
	// matches the file (replaced, truncated, or shorter than the acknowledged
	// offset) restarts at offset 0 in a new generation. It is never read at the old
	// offset, because the file may be shorter than that offset now.
	identityOK, err := projectionSourceOK(ctx, item.File, state)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	fileHead := head.FileHeadHash
	if identityOK && state.Generation > 0 && state.Offset > 0 {
		// The whole acknowledged prefix and file identity were verified above.
		// Keep this generation's original sample: a short file's sampled first
		// 512 bytes grow on append, which is not a rewrite. New generations still
		// use the current sample when identity/prefix verification fails.
		fileHead = state.FileHeadHash
	}
	from := state.Offset
	if !identityOK {
		from = 0
	}
	l.transcriptReads.Add(1)
	recs, err := livesync.ReadRawRecords(ctx, item.File, from, lim, decode)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	batch, err := planBoundedProjection(state, fileHead, identityOK, size, recs)
	if errors.Is(err, livesync.ErrNeedFullRead) {
		recs, err = livesync.ReadRawRecords(ctx, item.File, 0, lim, decode)
		if err != nil {
			return livesync.ProjectionBatch{}, err
		}
		batch, err = planBoundedProjection(state, fileHead, identityOK, size, recs)
	}
	if err != nil || batch.Empty() {
		return batch, err
	}
	// Stamp the envelope with the source identity and the prefix it ends on. ACK
	// stores both, so the next plan can prove the acknowledged bytes are intact.
	id, err := fileidentity.ID(item.File)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	prefix, _, err := livesync.PrefixDigest(ctx, item.File, batch.End.Offset, maxPrefixVerifyBytes)
	if err != nil {
		return livesync.ProjectionBatch{}, err
	}
	batch.Identity, batch.PrefixSHA256 = id, prefix
	return batch, nil
}

// maxProjectionManifestBytes bounds one projection manifest by its serialized size.
// The manifest travels base64 encoded inside a JSON request, and the Hub reads
// requests up to 1 MiB. 640 KiB encodes to about 853 KiB, which leaves room for the
// request fields around it. Raw record limits alone do not bound the serialized size,
// because JSON escaping can expand text.
const maxProjectionManifestBytes = 640 << 10

// planBoundedProjection plans the envelope and makes sure its serialized size fits.
// When it does not fit, the record span is halved. A single record that is still
// too large is sent with its offset and hash but without its text. The cursor
// still advances over it, so the projection cannot stall on one long record.
func planBoundedProjection(state livesync.ProjectionState, fileHead string, identityOK bool, size int64, recs []livesync.SourceRecord) (livesync.ProjectionBatch, error) {
	for {
		batch, err := livesync.PlanProjectionChecked(state, fileHead, identityOK, size, recs, redact.Text)
		if err != nil || batch.Empty() {
			return batch, err
		}
		raw, err := batch.Marshal()
		if err != nil {
			return livesync.ProjectionBatch{}, err
		}
		if len(raw) <= maxProjectionManifestBytes {
			return batch, nil
		}
		if len(recs) > 1 {
			recs = recs[:len(recs)/2]
			continue
		}
		if recs[0].Omitted {
			return livesync.ProjectionBatch{}, fmt.Errorf("投影记录省略后仍超过信封上限")
		}
		recs[0].Messages, recs[0].Omitted = nil, true
	}
}

// projectionSourceOK reports whether the acknowledged position still describes
// this file: same identity and same prefix bytes. A compressed source fails
// closed, because it cannot be read as an appended JSONL stream.
func projectionSourceOK(ctx context.Context, path string, state livesync.ProjectionState) (bool, error) {
	compressed, err := isCompressed(path)
	if err != nil {
		return false, err
	}
	if compressed {
		return false, fmt.Errorf("压缩或归档源不能投影")
	}
	if state.Generation == 0 || state.Offset == 0 {
		return true, nil
	}
	id, err := fileidentity.ID(path)
	if err != nil {
		return false, err
	}
	if id != state.Identity {
		return false, nil
	}
	prefix, _, err := livesync.PrefixDigest(ctx, path, state.Offset, maxPrefixVerifyBytes)
	if errors.Is(err, livesync.ErrPrefixShort) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return prefix == state.PrefixSHA256, nil
}

// replayDeltas uploads and commits every pending delta of this lineage. A task
// bound to an older lease, epoch, head or cursor is discarded, never replayed.
func (l *LiveSync) replayDeltas(ctx context.Context, store livesync.ObjectStore, token string, s lineage.State, nativePath string) error {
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
		if task.Publish == nil {
			// Written before live.publish was persisted with the task. No publish was
			// ever attempted for it, so the Hub never saw this batch. Discarding it is
			// safe. The cursor did not move, so the next plan rebuilds the delta. Without
			// this, the task would block the lineage forever.
			log.Printf("丢弃没有发布请求的旧增量任务：%s", task.ID)
			if err := ts.Remove(task); err != nil {
				return err
			}
			continue
		}
		fence := l.fenceCheck(token, s.ID, task.Manifest.Fence)
		task, err = livesync.ExecuteDelta(ctx, store, fence, ts, task)
		if err != nil {
			if refused(err) {
				_ = ts.Remove(task)
			}
			return err
		}
		// The same persisted request is resent until its receipt arrives.
		task, err = livesync.PublishDelta(ctx, l.publishFunc(token), ts, task)
		if err != nil {
			if refused(err) {
				_ = ts.Remove(task)
			}
			return err
		}
		ledger, ok, err := ls.Load(s.ID)
		if err != nil || !ok {
			return errors.Join(err, errors.New("增量游标缺失"))
		}
		if _, err := livesync.CommitDelta(ts, ls, s.ID, ledger, task, nativePath); err != nil {
			if errors.Is(err, livesync.ErrLedgerMismatch) {
				_ = ts.Remove(task)
			}
			return err
		}
	}
	return nil
}

// depCandidate is a companion file whose native bytes differ from the closure
// the cursor last committed.
type depCandidate struct {
	ref  livesync.DependencyRef
	path string
}

// closureChanges enumerates the current companion closure through the Agent
// adapter and compares native bytes with the committed closure. Missing
// companions are reported so the planner can refuse the delta.
func (l *LiveSync) closureChanges(item sessions.Session, ledger livesync.Ledger) ([]depCandidate, []string, error) {
	adapter, ok := l.engine.For(item.Agent)
	if !ok {
		return nil, nil, fmt.Errorf("缺少 %s 适配器", item.Agent)
	}
	layout, err := adapter.Layout(item)
	if err != nil {
		return nil, nil, err
	}
	files, _, err := adapter.Collect(layout)
	if err != nil {
		return nil, nil, err
	}
	have := map[string]livesync.DependencyRef{}
	for _, r := range ledger.Baseline.Dependencies {
		have[r.Logical] = r
	}
	var updates []depCandidate
	seen := map[string]bool{}
	for _, f := range files {
		if f.Kind == adapter.MainKind() {
			continue
		}
		seen[f.Logical] = true
		raw, err := livesync.FileDigest(f.NativePath)
		if err != nil {
			return nil, nil, err
		}
		if prev, ok := have[f.Logical]; ok && prev.RawSHA256 == raw {
			continue
		}
		info, err := os.Stat(f.NativePath)
		if err != nil {
			return nil, nil, err
		}
		if info.Size() > maxCompanionBytes {
			return nil, nil, fmt.Errorf("依赖文件超过上限：%s", f.Logical)
		}
		updates = append(updates, depCandidate{ref: livesync.DependencyRef{Logical: f.Logical, RawSHA256: raw, Size: info.Size()}, path: f.NativePath})
	}
	var missing []string
	for logical := range have {
		if !seen[logical] {
			missing = append(missing, logical)
		}
	}
	return updates, missing, nil
}

// uploadDependencies stages a sanitized copy of each changed companion and uploads
// it. The raw bytes never leave the Runner. The digest returned by the store is
// recorded as the object of the logical path.
func (l *LiveSync) uploadDependencies(ctx context.Context, store livesync.ObjectStore, check func(context.Context) error, updates []depCandidate) ([]livesync.DependencyRef, error) {
	// Compatibility helper for existing callers/tests. Production sendDelta
	// freezes these objects into its versioned task before any network upload.
	prepared, more, err := l.prepareDeltaDependencies(ctx, updates, livesync.MaxPreparedRawBytes, livesync.MaxPreparedSanitizedBytes)
	if err != nil {
		return nil, err
	}
	if more {
		return nil, errDeltaPreparationLimit
	}
	out := make([]livesync.DependencyRef, 0, len(prepared))
	for _, dependency := range prepared {
		if err := check(ctx); err != nil {
			return nil, err
		}
		digest, err := store.PutFile(ctx, livesync.DependencyKind, dependency.object.Path)
		if err != nil {
			return nil, err
		}
		if digest != dependency.ref.SHA256 {
			return nil, livesync.ErrObjectDigest
		}
		out = append(out, dependency.ref)
	}
	return out, nil
}

// sendDelta plans one byte-range delta from the acknowledged cursor, together
// with any changed companions. Without a committed baseline, or when the planner
// needs a new one, nothing automatic happens unless the operator enabled
// bootstrap. Dependency-only changes move the closure without moving the cursor.
func (l *LiveSync) sendDelta(ctx context.Context, token string, store livesync.ObjectStore, s lineage.State, c lineage.Copy, item sessions.Session) error {
	// The fence and expected head are read from the Hub now, after any canonical
	// flush in this tick, so they match what the Hub will compare.
	cur, err := l.currentLease(ctx, token, s, c)
	if err != nil {
		return err
	}
	s = cur
	planned := fenceOf(s)
	tr := l.trackOf(s.ID)
	tr.deltaMore = false
	ts := livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}
	// Never replan over an old pending request, including one that was accepted
	// by the Hub but lost its ACK. syncLease replays these before new planning.
	pending, err := ts.Load()
	if err != nil {
		return err
	}
	for _, task := range pending {
		if task.SourceKey == s.ID {
			return errDeltaPending
		}
	}
	ls := livesync.LedgerStore{Dir: l.dir}
	ledger, ok, err := ls.Load(s.ID)
	if err != nil {
		return err
	}
	if !ok {
		// A checkpoint the Hub already stores for this copy can start the ledger, whether
		// it was made by hand or by live capture. Only a checkpoint this Runner verifies
		// locally is accepted. Without one, live capture needs bootstrap.
		adopted, err := l.adoptCheckpoint(ctx, s, c, item)
		if err != nil {
			return err
		}
		if !adopted {
			if !l.bootstrap {
				return ErrNeedBaseline
			}
			return l.captureBaseline(ctx, token, s, c, item)
		}
		if ledger, ok, err = ls.Load(s.ID); err != nil || !ok {
			return errors.Join(err, errors.New("已采纳检查点但基线记录缺失"))
		}
	}
	in, err := l.deltaInput(ctx, item, ledger)
	if err != nil {
		return err
	}
	updates, missing, err := l.closureChanges(item, ledger)
	if err != nil {
		return err
	}
	in.MissingDependencies = missing
	dec := livesync.PlanDelta(ledger, in)
	if dec.Kind == livesync.DecisionBaseline {
		// A user-saved checkpoint can repair an existing ledger after rotation,
		// truncation or a closure change. Bootstrap authorizes new captures, not
		// adoption of an already committed checkpoint. Never reuse the broken base.
		adopted, err := l.adoptCheckpoint(ctx, s, c, item, ledger.Baseline.CheckpointID)
		if err != nil {
			return err
		}
		if adopted {
			if ledger, ok, err = ls.Load(s.ID); err != nil || !ok {
				return errors.Join(err, errors.New("已采纳检查点但基线记录缺失"))
			}
			// Re-evaluate once against the new cut. A concurrent rewrite must fail
			// closed rather than recursively cycling through old checkpoints.
			in, err = l.deltaInput(ctx, item, ledger)
			if err != nil {
				return err
			}
			updates, missing, err = l.closureChanges(item, ledger)
			if err != nil {
				return err
			}
			in.MissingDependencies = missing
			dec = livesync.PlanDelta(ledger, in)
		}
	}
	switch dec.Kind {
	case livesync.DecisionBlocked:
		return fmt.Errorf("原生源不支持增量（%s），游标保持不变", dec.Reason)
	case livesync.DecisionBaseline:
		if !l.bootstrap {
			return fmt.Errorf("%w（原因：%s）", ErrNeedBaseline, dec.Reason)
		}
		log.Printf("实时增量转为新基线（%s）：%s", dec.Reason, s.ID)
		return l.captureBaseline(ctx, token, s, c, item)
	}
	// Preparation below selects a stable bounded dependency prefix. Any tail
	// keeps deltaMore set so a quiet main transcript cannot strand companions.
	var raw []byte
	if dec.Kind == livesync.DecisionDelta {
		raw, dec.To, err = livesync.ReadScope(ctx, item.File, dec.From, livesync.MaxScopeBytes)
		if err != nil {
			return err
		}
		// A scope cut at the cap leaves the rest of the file for the next tick.
		if info, statErr := os.Stat(item.File); statErr == nil && dec.To < info.Size() {
			tr.deltaMore = true
		}
	} else {
		dec.To = dec.From
	}
	if len(raw) == 0 && len(updates) == 0 {
		return nil
	}
	if len(raw) == 0 {
		dec.Kind = livesync.DecisionNone
	}
	// Freeze a bounded local snapshot before fitting or uploading dependencies.
	// If one companion needs the full raw allowance, give it a dependency-only
	// task rather than exceeding the combined per-task preparation limit.
	prepared, more, err := l.prepareDeltaDependencies(ctx, updates,
		livesync.MaxPreparedRawBytes-int64(len(raw)),
		livesync.MaxPreparedSanitizedBytes-int64(len(livesync.SanitizeScope(raw))))
	if errors.Is(err, errDeltaNeedsDependencyOnly) && len(raw) > 0 {
		raw = nil
		dec = livesync.DeltaDecision{Kind: livesync.DecisionNone, From: ledger.Offset, To: ledger.Offset}
		tr.deltaMore = true
		prepared, more, err = l.prepareDeltaDependencies(ctx, updates, livesync.MaxPreparedRawBytes, livesync.MaxPreparedSanitizedBytes)
	}
	if err != nil {
		return err
	}
	if more {
		tr.deltaMore = true
	}
	checkpoint, err := l.baselineCheckpoint(s.ID)
	if err != nil {
		return err
	}
	rebase := ledger.LivePublished != checkpoint
	named := ""
	if rebase {
		named = checkpoint
	}
	fitted, err := l.fitDeltaTask(ledger, dec, raw, prepared, s, c, rebase, named)
	if err != nil {
		return err
	}
	if fitted.more {
		tr.deltaMore = true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	task, err := livesync.NewDeltaTask(ts.Dir, s.ID, fitted.manifest, raw)
	if err != nil {
		return err
	}
	task.LocalVersion = livesync.DeltaTaskVersion
	task.DependencyObjects = fitted.objects
	task.Publish = &fitted.publish
	// Version one persists the exact request and dependency objects BEFORE the
	// first dependency upload. Each dependency ACK is saved by ExecuteDelta.
	if err := ts.Save(task); err != nil {
		return err
	}
	task, err = livesync.ExecuteDelta(ctx, store, l.fenceCheck(token, s.ID, planned), ts, task)
	if err != nil {
		return err
	}
	task, err = livesync.PublishDelta(ctx, l.publishFunc(token), ts, task)
	if err != nil {
		return err
	}
	_, err = livesync.CommitDelta(ts, ls, s.ID, ledger, task, item.File)
	return err
}

// deltaInput describes the native source now. The prefix digest is recomputed
// over the acknowledged bytes, so a same-size rewrite in the middle is detected.
func (l *LiveSync) deltaInput(ctx context.Context, item sessions.Session, ledger livesync.Ledger) (livesync.DeltaInput, error) {
	info, err := os.Stat(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	if !info.Mode().IsRegular() {
		return livesync.DeltaInput{}, fmt.Errorf("原生会话文件类型已变化")
	}
	// Match the sample frozen at the baseline cut. Hashing the current first
	// 512 bytes would falsely call ordinary appends a rewrite while a small
	// baseline is still growing toward 512 bytes.
	headBytes := min(int64(512), ledger.Baseline.Offset, info.Size())
	head, _, err := livesync.PrefixDigest(ctx, item.File, headBytes, 512)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	historyBase, err := agents.HistoryBase(item.File, item.Agent)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	compressed, err := isCompressed(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	prefix := ""
	if ledger.Offset <= info.Size() {
		prefix, _, err = livesync.PrefixDigest(ctx, item.File, ledger.Offset, maxPrefixVerifyBytes)
		if err != nil {
			return livesync.DeltaInput{}, fmt.Errorf("已确认前缀无法校验：%w", err)
		}
	}
	return livesync.DeltaInput{
		FileHeadHash: head, Identity: identity, Size: info.Size(),
		HistoryBase: historyBase, PrefixSHA256: prefix, Compressed: compressed,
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
// ledger at its cut. It runs only when bootstrap is allowed or on an explicit
// manual save. The publish is charged to the budget first.
func (l *LiveSync) captureBaseline(ctx context.Context, token string, s lineage.State, c lineage.Copy, item sessions.Session) error {
	r := runner.ProtocolReceipt{LineageID: s.ID, Copy: c, Claim: s.Lease.Claim, Run: lineage.Run{ID: s.Lease.RunID, Runtime: s.Lease.Runtime, CopyID: c.ID}}
	cp, err := l.protocol.Capture(ctx, r, "live")
	if err != nil {
		return err
	}
	// A capture owns its snapshot identity. Never collapse different frozen
	// native/code packages merely because their canonical history heads match.
	if cp.ID == "" {
		cp.ID, err = runner.NewCheckpointID()
		if err != nil {
			return err
		}
	}
	r.Checkpoint = &cp
	raw, err := os.ReadFile(filepath.Join(l.objectDir, cp.Manifest))
	if err != nil {
		return err
	}
	manifest, err := l.engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	adapter, ok := l.engine.For(manifest.Agent)
	if !ok {
		return fmt.Errorf("缺少 %s 适配器", manifest.Agent)
	}
	var frozen string
	var deps []livesync.DependencyRef
	var total = int64(len(raw))
	for _, f := range manifest.Files {
		var size int64
		if info, err := os.Stat(filepath.Join(l.objectDir, f.SHA256)); err == nil {
			size = info.Size()
		}
		total += size
		if f.Kind == adapter.MainKind() {
			frozen = filepath.Join(l.objectDir, f.SHA256)
			continue
		}
		deps = append(deps, livesync.DependencyRef{Logical: f.Path, RawSHA256: f.SHA256, SHA256: f.SHA256, Size: size})
	}
	if frozen == "" {
		return fmt.Errorf("基线缺少主会话文件")
	}
	ok, err = l.budget().Reserve(time.Now(), total, l.budgetMax, liveBudgetWindow)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLiveBudget
	}
	if err := l.protocol.Publish(ctx, token, r); err != nil {
		return err
	}
	// The Hub learns a checkpoint only from checkpoint.put. Until it has this one,
	// it refuses every rebase that names it, so the ledger is saved after the put.
	put := lineage.Request{
		Version: lineage.Version, Action: "checkpoint.put", RequestID: newRequestID(), LineageID: s.ID,
		Runtime: s.Lease.Runtime, Copy: c, Claim: r.Claim, Checkpoint: &cp,
	}
	result, err := l.protocol.Transport.ProtocolAction(ctx, token, put)
	if err != nil {
		return err
	}
	cp, err = l.confirmedBaselineCheckpoint(ctx, token, s.ID, cp, result)
	if err != nil {
		return err
	}
	// Build the ledger only from the authoritative stored package. The content
	// comparison above includes its manifest, native cut, history and code binding.
	ledger, err := l.baselineLedger(ctx, s.ID, cp, manifest, item)
	if err != nil {
		return err
	}
	return livesync.LedgerStore{Dir: l.dir}.Save(s.ID, ledger)
}

// baselineLedger builds the live ledger of a checkpoint. The frozen main session
// supplies the head, the history base and the prefix digest at the cut. The current
// native file supplies the identity, so a file replaced after the cut is detected
// later by the planner.
func (l *LiveSync) baselineLedger(ctx context.Context, lineageID string, cp lineage.Checkpoint, manifest agentstate.Manifest, item sessions.Session) (livesync.Ledger, error) {
	adapter, ok := l.engine.For(manifest.Agent)
	if !ok {
		return livesync.Ledger{}, fmt.Errorf("缺少 %s 适配器", manifest.Agent)
	}
	var frozen string
	var deps []livesync.DependencyRef
	for _, f := range manifest.Files {
		if f.Kind == adapter.MainKind() {
			frozen = filepath.Join(l.objectDir, f.SHA256)
			continue
		}
		var size int64
		if info, err := os.Stat(filepath.Join(l.objectDir, f.SHA256)); err == nil {
			size = info.Size()
		}
		deps = append(deps, livesync.DependencyRef{Logical: f.Path, RawSHA256: f.SHA256, SHA256: f.SHA256, Size: size})
	}
	if frozen == "" {
		return livesync.Ledger{}, fmt.Errorf("基线缺少主会话文件")
	}
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		return livesync.Ledger{}, err
	}
	info, err := os.Stat(frozen)
	if err != nil {
		return livesync.Ledger{}, err
	}
	if !info.Mode().IsRegular() || cp.NativeCut.Offset < 0 || info.Size() != cp.NativeCut.Offset {
		return livesync.Ledger{}, lineage.ErrCheckpointLag
	}
	head, _, err := livesync.PrefixDigest(ctx, frozen, min(int64(512), cp.NativeCut.Offset), 512)
	if err != nil {
		return livesync.Ledger{}, err
	}
	historyBase, err := agents.HistoryBase(frozen, item.Agent)
	if err != nil {
		return livesync.Ledger{}, err
	}
	prefix, hasher, err := livesync.PrefixDigest(ctx, frozen, cp.NativeCut.Offset, maxPrefixVerifyBytes)
	if err != nil {
		return livesync.Ledger{}, err
	}
	return livesync.Ledger{
		SourceKey: lineageID,
		Baseline: livesync.Baseline{
			ManifestSHA256: cp.Manifest, FileHeadHash: head, Identity: identity,
			Offset: cp.NativeCut.Offset, HistoryBase: historyBase, Dependencies: deps,
			CheckpointID: cp.ID,
		},
		Offset: cp.NativeCut.Offset, PrefixSHA256: prefix, Hasher: hasher,
	}, nil
}

// adoptCheckpoint starts the live ledger from a checkpoint the Hub already stores for
// this copy. A manual full checkpoint qualifies, and so does a live baseline. The
// Runner accepts one only after it verifies the checkpoint locally. The manifest
// must match its digest. The frozen main session must match the manifest. The
// current native file must start with the same bytes up to the cut. The cut must
// re-derive to the same native cut. It returns false when no checkpoint verifies.
func (l *LiveSync) adoptCheckpoint(ctx context.Context, s lineage.State, c lineage.Copy, item sessions.Session, excluded ...string) (bool, error) {
	var candidates []lineage.Checkpoint
	for _, cp := range s.Checkpoints {
		skip := false
		for _, id := range excluded {
			skip = skip || cp.ID == id
		}
		if !skip && !cp.Archived && cp.Claim.CopyID == c.ID && cp.Claim.Runtime.DeviceID == c.DeviceID && cp.NativeCut.Offset > 0 {
			candidates = append(candidates, cp)
		}
	}
	// The furthest verified cut wins. Ties break by ID, so the choice is stable.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].NativeCut.Offset != candidates[j].NativeCut.Offset {
			return candidates[i].NativeCut.Offset > candidates[j].NativeCut.Offset
		}
		return candidates[i].ID < candidates[j].ID
	})
	for _, cp := range candidates {
		manifest, ok, err := l.verifyCheckpoint(ctx, cp, item)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		ledger, err := l.baselineLedger(ctx, s.ID, cp, manifest, item)
		if err != nil {
			return false, err
		}
		// Matching the main prefix is necessary but not sufficient. A checkpoint
		// whose history_base or companion closure is no longer usable would leave
		// the sender stuck again; try the next candidate without changing disk.
		in, err := l.deltaInput(ctx, item, ledger)
		if err != nil {
			return false, err
		}
		_, missing, err := l.closureChanges(item, ledger)
		if err != nil {
			return false, err
		}
		in.MissingDependencies = missing
		if dec := livesync.PlanDelta(ledger, in); dec.Kind == livesync.DecisionBaseline || dec.Kind == livesync.DecisionBlocked {
			continue
		}
		if err := (livesync.LedgerStore{Dir: l.dir}).Save(s.ID, ledger); err != nil {
			return false, err
		}
		log.Printf("实时增量从已验证的检查点建立基线：%s（%s）", s.ID, cp.ID)
		return true, nil
	}
	return false, nil
}

// verifyCheckpoint checks one checkpoint against this Runner's own bytes. It returns
// the parsed manifest and true only when every check passes. A missing local copy is
// not an error, because another machine may have made the checkpoint.
func (l *LiveSync) verifyCheckpoint(ctx context.Context, cp lineage.Checkpoint, item sessions.Session) (agentstate.Manifest, bool, error) {
	if !lineage.ValidHash(cp.Manifest) || cp.NativeCut.Offset < 0 {
		return agentstate.Manifest{}, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(l.objectDir, cp.Manifest))
	if errors.Is(err, os.ErrNotExist) {
		return agentstate.Manifest{}, false, nil
	}
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != cp.Manifest {
		return agentstate.Manifest{}, false, nil
	}
	manifest, err := l.engine.ReadManifest(raw)
	if err != nil || manifest.Agent != item.Agent || manifest.SessionKey != item.Key {
		return agentstate.Manifest{}, false, nil
	}
	adapter, ok := l.engine.For(manifest.Agent)
	if !ok {
		return agentstate.Manifest{}, false, nil
	}
	var frozen string
	for _, f := range manifest.Files {
		if f.Kind == adapter.MainKind() {
			frozen = filepath.Join(l.objectDir, f.SHA256)
		}
	}
	if frozen == "" {
		return agentstate.Manifest{}, false, nil
	}
	// A baseline describes the entire frozen main object, not a hidden suffix.
	// Reject mismatched sizes/types before hashing or decoding the object.
	info, err := os.Stat(frozen)
	if errors.Is(err, os.ErrNotExist) {
		return agentstate.Manifest{}, false, nil
	}
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	if !info.Mode().IsRegular() || info.Size() != cp.NativeCut.Offset {
		return agentstate.Manifest{}, false, nil
	}
	// The frozen file must still be the object the manifest names.
	frozenDigest, err := livesync.FileDigest(frozen)
	if errors.Is(err, os.ErrNotExist) {
		return agentstate.Manifest{}, false, nil
	}
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	if frozenDigest != filepath.Base(frozen) {
		return agentstate.Manifest{}, false, nil
	}
	// The native bytes before the cut must equal the frozen bytes before the cut.
	nativePrefix, _, err := livesync.PrefixDigest(ctx, item.File, cp.NativeCut.Offset, maxPrefixVerifyBytes)
	if errors.Is(err, livesync.ErrPrefixShort) {
		return agentstate.Manifest{}, false, nil
	}
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	frozenPrefix, _, err := livesync.PrefixDigest(ctx, frozen, cp.NativeCut.Offset, maxPrefixVerifyBytes)
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	if nativePrefix != frozenPrefix {
		return agentstate.Manifest{}, false, nil
	}
	// The cut itself must re-derive from those bytes, so the offset and records agree.
	f, err := os.Open(frozen)
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	defer f.Close()
	tr, err := lineage.ReadTranscript(ctx, f, l.adapters[item.Agent])
	if err != nil {
		return agentstate.Manifest{}, false, nil
	}
	if !tr.Complete || tr.Cut != cp.NativeCut || tr.Heads[len(tr.Heads)-1] != cp.CoversThrough {
		return agentstate.Manifest{}, false, nil
	}
	return manifest, true, nil
}

// chargeLive reserves n bytes of the persisted hourly budget. The budget lives in the
// data directory, so a restart cannot reset it. A refused reservation returns
// ErrLiveBudget and nothing is sent.
func (l *LiveSync) chargeLive(n int64) error {
	ok, err := l.budget().Reserve(time.Now(), n, l.budgetMax, liveBudgetWindow)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLiveBudget
	}
	return nil
}
