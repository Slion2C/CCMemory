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
	"sync"
	"sync/atomic"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/transport/hubclient"
)

const (
	// A prefix proof is streamed with fixed memory in the preparation pool.
	// This is a source/object admission limit, NOT bytes read per tick or a
	// claim that arbitrary mutable prefixes can be proven incrementally.
	maxPrefixVerifyBytes int64 = liveNativeSourceMaxBytes
	// maxCompanionBytes bounds one companion file uploaded by a delta.
	maxCompanionBytes int64 = 64 << 20
	// maxDependencyUpdatesPerDelta bounds the companion updates in one delta manifest.
	maxDependencyUpdatesPerDelta = 256
	// liveTick is how often the worker looks at leases. An idle pass only reads
	// the in-memory snapshot and stats each leased native file: no transcript
	// parse, directory scan or network request. Dependency polling keeps its own
	// 30s cadence and diagnostics their own 30s cadence, so a one-second tick
	// shortens observation latency without adding background traffic.
	liveTick = 1 * time.Second
	// liveGCCadence is the local artifact collection period. It deliberately uses
	// the dependency poll's low-frequency scale: a one-second idle tick must not
	// scan directories, and staged/cursor files only become collectable after a
	// task is removed or an upload finishes.
	liveGCCadence = 5 * time.Minute
	// liveGCStagedAge keeps a staged dependency copy for a while even when no task
	// references it yet. Preparation writes the copy before the worker saves its
	// task, and the worker's tick is the only place that can load that task.
	liveGCStagedAge = time.Hour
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
// historyBase is a no-op when a test fixture did not inject capabilities; an
// empty value is the existing Claude behaviour.
func (l *LiveSync) historyBase(path, agent string) (string, error) {
	if l.agents == nil {
		return "", nil
	}
	return l.agents.HistoryBase(path, agent)
}

type LiveSync struct {
	dir string
	// derivedDir holds the materialized transcripts of Agents whose native store
	// is not directly readable (agy, opencode). Live observation must refresh the
	// derived file before it stats the source.
	derivedDir string
	// transcriptReads counts native transcript reads started by a tick. Tests read it
	// to prove that an idle tick does not read the source at all.
	transcriptReads atomic.Int64
	// scanCache holds, per native file, the cut of the last transcript read and the
	// canonical head at that cut. The next read extends from there.
	scanCache map[string]canonicalScanCache
	// prefixDigests is shared with the protocol runner's observation pool: one
	// append rehashes the acknowledged prefix once, not once per channel.
	prefixDigests *livesync.PrefixDigestCache
	// tasks memoizes durable delta/baseline task facts for one worker pass.
	tasksMu sync.Mutex
	tasks   *liveTaskCache
	// scanHook is a test seam, run between the prefix proof and the parse of a transcript read.
	scanHook func()
	// tickHook is a test seam run at each tick start, so tests can prove which loop
	// event (ticker vs preparation wake) started a pass.
	tickHook  func()
	hubURL    string
	adapters  map[string]sessions.TranscriptAdapter
	agents    AgentCapabilities
	engine    *agentstate.Engine
	source    runner.WorkspaceSource
	snapshots snapshotSource
	publisher livePublisher
	protocol  *runner.ProtocolRunner
	objectDir string
	budgetMax int64
	bootstrap bool
	// projectionEnabled is the opt-in history-projection channel. Canonical
	// history is what the Hub conversation view renders, so projection stays off
	// by default and never consumes budget unless an operator enables it.
	projectionEnabled bool
	autoListen        bool
	canonDB           livesync.Debounce
	deltaDB           livesync.Debounce
	projDB            livesync.Debounce

	// store overrides the blob uploader. Only tests set it.
	store livesync.ObjectStore

	// clock overrides time.Now for budget windows and the scheduler. Only tests set it.
	clock func() time.Time
	// unitLimit and unitSpent meter one scheduled unit of work. A zero limit is
	// unlimited, which is what syncLease uses. Only the worker goroutine touches them.
	unitLimit, unitSpent int64
	sched                liveScheduler

	prepareMu             sync.Mutex
	preparations          *livePreparations
	preparationCloseError error
	// prepReady wakes Run when a background preparation completes successfully,
	// so the prepared snapshot is consumed on the next tick instead of waiting for
	// the ticker. Capacity one coalesces bursts; only Run reads it.
	prepReady chan struct{}

	mu    sync.Mutex
	offer livesync.OfferStore
	track map[string]*sourceTrack
	done  chan struct{}

	// lastPause holds, per lineage, the pause reason already logged. A tick that repeats
	// the same reason stays quiet so a persistent condition does not bury the log.
	lastPause   map[string]string
	lastPauseMu sync.Mutex
	// gcNext schedules the local artifact collection pass. Only the worker
	// goroutine reads or writes it, so a one-second idle tick stays in memory.
	gcNext time.Time
}

// sourceTrack holds the change observations of one lineage. dirty times reset
// only after a successful commit, so a busy source still reaches MaxWait.
type sourceTrack struct {
	sig                string
	canon, delta, proj changeTracking
	// deltaMore and projMore report that the last pass left work for the next tick:
	// a truncated scope, chunked dependencies, or a partial projection batch.
	deltaMore, projMore bool
	// canonMore reports that a bounded canonical flush left record bodies behind.
	// Delta planning and baselines wait for the tail to reach the Hub.
	canonMore bool
	// canonYielded, deltaYielded and projYielded record that the channel's last
	// scheduled unit queued a background preparation and returned errUnitYield.
	// PrepReady wakes the worker as soon as that preparation finishes; the scheduler
	// must re-enter for it even when the native signature is unchanged and the
	// in-memory debounce is not due, or a restart's persisted task waits a whole
	// DeltaInterval. A flag clears only when a completed unit consumed its result.
	canonYielded, deltaYielded, projYielded bool
	// Dependency discovery is independent of the main transcript signature.
	// Its low-frequency metadata-only sample never wakes projection/canonical.
	dependencyNext        time.Time
	dependencyFingerprint string
	dependencySampled     bool
	// nextReportAt throttles live-status reports in memory. Without it an idle
	// one-second tick would read the status and outbox files just to discover the
	// 30s rate limit.
	nextReportAt time.Time
	// materializedAt rate-limits derived refresh for this lineage. materializeErr
	// deduplicates the warning when the refresh keeps failing.
	materializedAt time.Time
	materializeErr string
}

// changeTracking is one channel's last-change and first-unsent markers. Both
// clear only after a successful commit, so a busy source still reaches MaxWait.
// changed drives the quiet period; dirty is the age of the oldest unsent change.
type changeTracking struct {
	changed time.Time
	dirty   time.Time
}

// mark records an observed change. dirty survives until a commit, so continuous
// writes do not postpone the MaxWait fallback.
func (c *changeTracking) mark(now time.Time) {
	c.changed = now
	if c.dirty.IsZero() {
		c.dirty = now
	}
}

// commit records a successful batch. The dirty marker always resets; the change
// marker survives only while the channel still has a bounded tail.
func (c *changeTracking) commit(more bool) {
	c.dirty = time.Time{}
	if !more {
		c.changed = time.Time{}
	}
}

// clear drops both markers after a channel fully drained.
func (c *changeTracking) clear() {
	c.changed, c.dirty = time.Time{}, time.Time{}
}

// pending reports unsent work observed in memory (a persisted task is separate).
func (c *changeTracking) pending() bool { return !c.changed.IsZero() }

func (c *changeTracking) due(db livesync.Debounce, now time.Time) bool {
	return db.Due(now, c.changed, c.dirty)
}

// NewLiveSync wires the worker to the protocol runner's capture and publish hooks.
func NewLiveSync(cfg Options, p *runner.ProtocolRunner, source runner.WorkspaceSource, hub Hub, adapters map[string]sessions.TranscriptAdapter) *LiveSync {
	engine := cfg.State
	if engine == nil && cfg.Agents != nil {
		engine = cfg.Agents.StateEngine()
	}
	prefixDigests := (*livesync.PrefixDigestCache)(nil)
	if p != nil {
		prefixDigests = p.PrefixDigests
	}
	if prefixDigests == nil {
		prefixDigests = livesync.NewPrefixDigestCache()
	}
	// An empty data dir has no derived store; leave the refresh disabled rather
	// than writing a relative "derived" directory.
	derivedDir := ""
	if cfg.DataDir != "" {
		derivedDir = sessionfs.DerivedBase(cfg.DataDir)
	}
	l := &LiveSync{
		dir:               filepath.Join(cfg.DataDir, "runner", "live"),
		derivedDir:        derivedDir,
		hubURL:            cfg.HubURL,
		adapters:          adapters,
		agents:            cfg.Agents,
		engine:            engine,
		prefixDigests:     prefixDigests,
		source:            source,
		snapshots:         hub,
		publisher:         hub,
		protocol:          p,
		objectDir:         filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"),
		budgetMax:         cfg.DeltaBytesPerHour,
		bootstrap:         cfg.LiveBootstrap,
		canonDB:           livesync.NewDebounce(canonicalInterval(cfg)),
		deltaDB:           livesync.NewDebounce(cfg.DeltaInterval),
		projDB:            livesync.NewDebounce(livesync.DefaultProjectionQuiet),
		projectionEnabled: cfg.LiveProjection,
		autoListen:        cfg.AutoListen,
		prepReady:         make(chan struct{}, 1),
		track:             map[string]*sourceTrack{},
		done:              make(chan struct{}),
	}
	// Create the durable state directories once, so a one-second idle tick never
	// performs file-system setup. Write failures remain visible where they happen.
	if err := os.MkdirAll(filepath.Join(l.dir, "deltas"), 0o700); err != nil {
		log.Printf("live state directory unavailable (%s): %v", l.dir, err)
	}
	return l
}

// canonicalInterval resolves the canonical quiet period. It is normally shorter
// than the delta interval: canonical history is what the Hub conversation view
// renders. A delta interval below the canonical default wins, so an operator
// that asked for faster deltas never gets a slower canonical flush.
func canonicalInterval(cfg Options) time.Duration {
	interval := cfg.CanonicalInterval
	if interval <= 0 {
		interval = livesync.DefaultCanonicalQuiet
		if cfg.DeltaInterval > 0 && cfg.DeltaInterval < interval {
			interval = cfg.DeltaInterval
		}
	}
	return interval
}

// Offer records the latest snapshot. It never blocks.
func (l *LiveSync) Offer(token string, snap lineage.Snapshot) {
	l.offer.Set(token, snap)
}

// Done closes when Run returns.
func (l *LiveSync) Done() <-chan struct{} { return l.done }

// TickOnce runs one live pass at an explicit time. Callers that drive the
// worker deterministically advance the debounce clock without its ticker.
func (l *LiveSync) TickOnce(ctx context.Context, now time.Time) error {
	l.clock = func() time.Time { return now }
	l.tick(ctx)
	return ctx.Err()
}

// Dir is the worker's durable state directory. Tests inspect ledgers and tasks
// through it; production never needs the path.
func (l *LiveSync) Dir() string { return l.dir }

// SetBootstrap enables or disables automatic baseline bootstrap at runtime.
// Options sets the initial value.
func (l *LiveSync) SetBootstrap(v bool) { l.bootstrap = v }

// SetProjectionEnabled enables or disables the opt-in projection channel at
// runtime. Options sets the initial value. Call it before Run starts, or from the
// worker goroutine; it intentionally carries no lock.
func (l *LiveSync) SetProjectionEnabled(v bool) { l.projectionEnabled = v }

// SyncLease runs one lease pass at an explicit time for callers that drive a
// specific Hub state instead of waiting for the worker ticker.
func (l *LiveSync) SyncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	return l.syncLease(ctx, now, token, snap, s)
}

// Run ticks until ctx ends. A failed item is logged and retried on a later tick.
func (l *LiveSync) Run(ctx context.Context) {
	defer close(l.done)
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := l.closePreparations(shutdown); err != nil {
			l.prepareMu.Lock()
			l.preparationCloseError = err
			l.prepareMu.Unlock()
			log.Printf("live preparation shutdown incomplete: %v", err)
		}
	}()
	ticker := time.NewTicker(liveTick)
	defer ticker.Stop()
	l.runLoop(ctx, ticker.C)
}

// runLoop is the Run select loop. It is separate so a test can prove the
// preparation wake path without waiting for the production ticker.
func (l *LiveSync) runLoop(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			l.tick(ctx)
		case <-l.prepReady:
			// A local read finished; consume it now instead of waiting up to one tick.
			l.tick(ctx)
		}
	}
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

// currentLease reads this lineage from the Hub now. A live request carries the
// canonical head and the lease the Hub compares it with. A snapshot from earlier
// in the tick is stale once a canonical flush has moved the head, so the request
// is built from this read. A lease that is no longer this Runner's is refused.
func (l *LiveSync) currentLease(ctx context.Context, token string, s lineage.State, c lineage.Copy) (lineage.State, error) {
	snap, err := l.snapshots.ProtocolSnapshot(ctx, token)
	if err != nil {
		return lineage.State{}, err
	}
	l.learnLiveCapabilities(snap)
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
func (l *LiveSync) flushCanonical(ctx context.Context, token string, runtime lineage.Runtime, s lineage.State, c lineage.Copy, item sessions.Session, maxBatches int) error {
	// The budget and the persisted request both live here, so the directory must exist.
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	// A prior scheduled unit may already have advanced the Hub head. Refresh
	// both head and authority before planning, while replay keeps its exact request.
	st, err := l.currentLease(ctx, token, s, c)
	if err != nil {
		return err
	}
	spentBeforeReplay := l.unitSpent
	if err := l.replayCanonical(ctx, token, runtime, &st); err != nil {
		return err
	}
	if l.unitSpent > spentBeforeReplay {
		// The saved immutable batch needs no new source read to replay. A
		// bounded turn ends here; the next fresh read determines the tail.
		l.trackOf(s.ID).canonMore = true
		if maxBatches > 0 {
			maxBatches--
			if maxBatches == 0 {
				return nil
			}
		}
		// A receipt may describe an older committed head than today's tip.
		st, err = l.currentLease(ctx, token, s, c)
		if err != nil {
			return err
		}
	}
	for {
		scan, err := l.readCanonicalScan(ctx, item, st.HistoryHead)
		if err != nil {
			return err
		}
		var target int64
		if l.unitLimit > 0 {
			target = max(int64(1), l.unitLimit-l.unitSpent)
		}
		hooks := &runner.CanonicalHooks{
			MaxRequestBytes: min(l.budgetMax, maxLiveRequestBytes), TargetRequestBytes: target, MaxBatches: maxBatches,
			Plan:  func(q lineage.Request) error { return l.saveCanonicalTask(s.ID, q) },
			Acked: func(lineage.Request) error { return os.Remove(l.canonicalTaskPath(s.ID)) },
		}
		before := st.HistoryHead
		err = l.protocol.FlushCanonical(ctx, token, runtime, &st, c, scan, l.chargeLive, hooks)
		var limit *runner.CanonicalRequestLimitError
		if errors.As(err, &limit) && limit.Limit == l.budgetMax {
			return &livesync.BudgetCapacityError{Requested: limit.Size, Limit: limit.Limit}
		}
		if err != nil {
			return err
		}
		more := l.scanCache[item.File].more || st.HistoryHead.Records < scan.Heads[len(scan.Heads)-1].Records
		l.trackOf(s.ID).canonMore = more
		if maxBatches > 0 || !more {
			return nil
		}
		if st.HistoryHead == before {
			return lineage.ErrCheckpointLag
		}
		// Unlimited compatibility/finalization callers drain every bounded
		// window, without retaining the complete native transcript in memory.
	}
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
	res, err := l.protocol.Send(ctx, token, q)
	if errors.Is(err, lineage.ErrConflict) {
		// The head moved on without this batch. The task no longer describes the chain.
		return os.Remove(path)
	}
	if err != nil {
		return err
	}
	if res.State == nil || res.State.ID != s.ID || res.State.HistoryHead != q.ResultingHead {
		return lineage.ErrConflict
	}
	*s = *res.State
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
	if l.track == nil {
		// Tests construct LiveSync directly; production initializes the map in
		// NewLiveSync.
		l.track = map[string]*sourceTrack{}
	}
	tr := l.track[lineageID]
	if tr == nil {
		tr = &sourceTrack{}
		l.track[lineageID] = tr
	}
	return tr
}

// derivedRoot mirrors the catalog's derived layout so a live refresh writes the
// same file the source snapshot points at.
func (l *LiveSync) derivedRoot(agent, home string) string {
	return sessionfs.DerivedRoot(l.derivedDir, agent, home)
}

// liveSourceLookup is one source snapshot grouped by native key for a single
// worker pass. Building it once removes the per-copy Snapshot + EvalSymlinks
// storm from the one-second tick.
type liveSourceLookup struct {
	index map[string][]sessions.Session
	err   error
}

func (v *liveSourceLookup) find(c lineage.Copy) (sessions.Session, error) {
	if v == nil {
		return sessions.Session{}, errors.New("原生会话源索引缺失")
	}
	if v.err != nil {
		return sessions.Session{}, v.err
	}
	return findSourceIn(v.index, c)
}

// sourceIndex groups already discovered sessions by catalog key. The key is the
// exact join condition; the home identity is only verified for matching keys.
func sourceIndex(items []sessions.Session) map[string][]sessions.Session {
	out := make(map[string][]sessions.Session, len(items))
	for _, item := range items {
		out[item.Key] = append(out[item.Key], item)
	}
	return out
}

// sourceLookup snapshots the source once and indexes it for every lease in this
// pass. A snapshot failure is kept in the lookup, so each turn reports it like
// the per-turn read used to.
func (l *LiveSync) sourceLookup(ctx context.Context, device string) *liveSourceLookup {
	items, _, err := l.source.Snapshot(ctx, device)
	if err != nil {
		return &liveSourceLookup{err: err}
	}
	return &liveSourceLookup{index: sourceIndex(items)}
}

// findSourceIn returns the native file that backs a copy on this Runner. It
// first requires the exact catalog key, then compares filesystem identity with
// pathidentity.SameExisting: Windows drive-letter casing and symlinked homes
// match without resolving every session's home on each tick.
func findSourceIn(index map[string][]sessions.Session, c lineage.Copy) (sessions.Session, error) {
	for _, item := range index[c.NativeKey] {
		if item.Key != c.NativeKey {
			continue
		}
		if c.HomeID == "" || pathidentity.SameExisting(item.Home, c.HomeID) {
			return item, nil
		}
	}
	return sessions.Session{}, errors.New("原生会话文件不可用")
}

// findSource returns the native file that backs a copy on this Runner. Direct
// callers (syncLease, tests) take one snapshot and reuse the same matcher.
func (l *LiveSync) findSource(ctx context.Context, device string, c lineage.Copy) (sessions.Session, error) {
	lookup := l.sourceLookup(ctx, device)
	return lookup.find(c)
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
	if l.store != nil {
		// Test-only in-memory CAS: charge the whole file once per upload attempt.
		return &budgetedStore{inner: l.store, charge: l.chargeLive, scheduled: func() bool { return l.sched.active }}
	}
	// Real uploads charge every request attempt. Dedupe still pays for init.
	client := &hubclient.BlobClient{HubURL: l.hubURL, Token: token, LineageID: lineageID, CopyID: c.ID, Project: project, OnSend: l.chargeBlob}
	client.OnUploadPlan = func(_, _ int64) error {
		// An unusually large init may itself cross the soft turn allowance.
		// Always permit one following part (or complete) to attempt progress,
		// otherwise every retry would spend only init bytes forever. The hard
		// window reservation and liveBlobStore's actual-part capacity check
		// still apply. Any overshoot remains charged to this flow's debt.
		if l.unitLimit > 0 && l.unitSpent >= l.unitLimit {
			l.unitLimit = l.unitSpent + 1
		}
		return nil
	}
	return &LiveBlobStore{Client: client, SessionKey: "device:" + device + ":" + c.NativeKey, Capacity: l.budgetMax,
		cursorDir: filepath.Join(l.dir, "blob-cursors"), scheduled: func() bool { return l.sched.active }, prepareFile: l.prepareFrozenBlob,
		clock: l.now}
}

func (l *LiveSync) budget() livesync.BudgetStore {
	return livesync.BudgetStore{Path: filepath.Join(l.dir, "budget.json")}
}

type budgetedStore struct {
	inner     livesync.ObjectStore
	charge    func(int64) error
	scheduled func() bool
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

type LiveBlobStore struct {
	Client     *hubclient.BlobClient
	SessionKey string
	Capacity   int64
	// Scheduled uploads persist one server-owned Blob step per worker unit.
	// Direct compatibility callers retain the existing whole-object Upload.
	cursorDir   string
	scheduled   func() bool
	prepareFile func(context.Context, string, string, int64) (*hubclient.FrozenBlobProof, error)
	// clock is the worker's clock. It is read only on the scheduler's goroutine.
	clock func() time.Time
}

func (b *LiveBlobStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	if b.scheduled != nil && b.scheduled() {
		return b.putFileStep(ctx, kind, path)
	}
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
	cur, err := l.currentLease(ctx, token, s, c)
	if err != nil {
		return err
	}
	prepared, err := l.projectionPreparation(ctx, adapter, item, state, size, cur.Lease.Claim)
	if err != nil {
		return err
	}
	batch = prepared.Batch
	if batch.Empty() {
		return nil
	}
	// Preparation may take longer than a canonical unit. Bind NEW unsent
	// requests to the fresh head; old persisted outboxes above are untouched.
	cur, err = l.currentLease(ctx, token, cur, c)
	if err != nil {
		return err
	}
	batch, q, err := l.fitProjectionRequestWithProofs(ctx, store, cur, c, item, state, batch, size, prepared.Proofs)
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
	prepared, err := l.planProjectionData(ctx, adapter, item, state, size)
	return prepared.Batch, err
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
	// Replay saves task state and removes committed tasks; cached facts must be
	// reloaded by the next scheduler question in this same pass.
	defer l.invalidateDeltaTasks(s.ID)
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
	return l.closureChangesContext(context.Background(), item, ledger)
}

func (l *LiveSync) closureChangesContext(ctx context.Context, item sessions.Session, ledger livesync.Ledger) ([]depCandidate, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	adapter, ok := l.engine.For(item.Agent)
	if !ok {
		return nil, nil, fmt.Errorf("缺少 %s 适配器", item.Agent)
	}
	// An opaque package has no per-session file closure; there is nothing to
	// diff or upload as a native delta.
	if _, opaque := adapter.(agentstate.OpaquePackageAdapter); opaque {
		return nil, nil, nil
	}
	layout, err := adapter.Layout(item)
	if err != nil {
		return nil, nil, err
	}
	files, _, err := adapter.Collect(layout)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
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
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		info, err := os.Lstat(f.NativePath)
		if err != nil {
			return nil, nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("依赖文件类型不支持")
		}
		if info.Size() > maxCompanionBytes {
			return nil, nil, fmt.Errorf("依赖文件超过上限：%s", f.Logical)
		}
		proofs, err := l.prefixDigests.ProofsForFile(ctx, f.NativePath, []int64{info.Size()}, maxCompanionBytes)
		if err != nil {
			return nil, nil, err
		}
		after, err := os.Stat(f.NativePath)
		if err != nil {
			return nil, nil, err
		}
		if !os.SameFile(info, after) || info.Size() != after.Size() || info.ModTime() != after.ModTime() {
			return nil, nil, errSourceChanged
		}
		raw := proofs[info.Size()].SHA256
		if prev, ok := have[f.Logical]; ok && prev.RawSHA256 == raw {
			continue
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

// sendDelta plans one delta unit. It owns the continuation marker: a unit that
// queues a background preparation and yields keeps the marker that was already
// there, because only a unit that consumed the prepared result may clear it.
// Clearing it before the asynchronous preparation would make the prepReady wake
// look idle. A unit that reaches a decision publishes whatever it planned.
func (l *LiveSync) sendDelta(ctx context.Context, token string, store livesync.ObjectStore, s lineage.State, c lineage.Copy, item sessions.Session) error {
	tr := l.trackOf(s.ID)
	previousMore := tr.deltaMore
	tr.deltaMore = false
	err := l.sendDeltaUnit(ctx, token, store, s, c, item)
	if errors.Is(err, errUnitYield) {
		tr.deltaMore = tr.deltaMore || previousMore
	}
	return err
}

// sendDeltaUnit plans one delta from the acknowledged cursor, together with any
// changed companions. Without a committed baseline, or when the planner needs a
// new one, nothing automatic happens unless the operator enabled bootstrap.
// Dependency-only changes move the closure without moving the cursor.
func (l *LiveSync) sendDeltaUnit(ctx context.Context, token string, store livesync.ObjectStore, s lineage.State, c lineage.Copy, item sessions.Session) error {
	// This unit may persist, advance or remove a delta task; the cached task facts
	// must be reloaded on the next question, not just at the next tick.
	defer l.invalidateDeltaTasks(s.ID)
	// The fence and expected head are read from the Hub now, after any canonical
	// flush in this tick, so they match what the Hub will compare.
	cur, err := l.currentLease(ctx, token, s, c)
	if err != nil {
		return err
	}
	s = cur
	// A durable baseline task owns the lineage until it commits or is retired. Planning
	// a delta now would start from the old cursor.
	if l.pendingBaselineTask(s.ID) {
		return l.resumeBaseline(ctx, token, s.ID, item)
	}
	planned := fenceOf(s)
	tr := l.trackOf(s.ID)
	ts := livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}
	// Never replan over an old pending request, including one that was accepted
	// by the Hub but lost its ACK. syncLease replays these before new planning.
	if l.pendingDeltaTasks(s.ID) {
		return errDeltaPending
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
	preparedSource, err := l.prepareDeltaSource(ctx, s.ID, item, ledger, s.Lease.Claim, tr.dependencyFingerprint)
	if err != nil {
		return err
	}
	dec := preparedSource.Decision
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
			preparedSource, err = l.prepareDeltaSource(ctx, s.ID, item, ledger, s.Lease.Claim, tr.dependencyFingerprint)
			if err != nil {
				return err
			}
			dec = preparedSource.Decision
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
	// The I/O owner returned only frozen payload data. Channel tracks, the
	// final fresh fence, task persistence and all sends remain on this worker.
	raw, prepared := preparedSource.Raw, preparedSource.Dependencies
	tr.deltaMore = preparedSource.More
	if len(raw) == 0 && len(prepared) == 0 {
		return nil
	}
	cur, err = l.currentLease(ctx, token, s, c)
	if err != nil {
		return err
	}
	s = cur
	planned = fenceOf(s)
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
	if info.Size() > liveNativeSourceMaxBytes {
		return livesync.DeltaInput{}, livesync.ErrPrefixTooLarge
	}
	// Match the sample frozen at the baseline cut. Hashing the current first
	// 512 bytes would falsely call ordinary appends a rewrite while a small
	// baseline is still growing toward 512 bytes.
	headBytes := min(int64(512), ledger.Baseline.Offset, info.Size())
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	historyBase, err := l.historyBase(item.File, item.Agent)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	compressed, err := isCompressed(item.File)
	if err != nil {
		return livesync.DeltaInput{}, err
	}
	cuts := []int64{headBytes}
	if ledger.Offset <= info.Size() {
		cuts = append(cuts, ledger.Offset)
	}
	proofs, err := l.prefixDigests.ProofsForFile(ctx, item.File, cuts, maxPrefixVerifyBytes)
	if err != nil {
		return livesync.DeltaInput{}, fmt.Errorf("已确认前缀无法校验：%w", err)
	}
	head := proofs[headBytes].SHA256
	prefix := ""
	if ledger.Offset <= info.Size() {
		prefix = proofs[ledger.Offset].SHA256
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
	return l.captureBaselineTask(ctx, token, s, c, item)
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
	info, err := os.Lstat(frozen)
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
	historyBase, err := l.historyBase(frozen, item.Agent)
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
	return l.adoptCheckpointPrepared(ctx, s, c, item, excluded)
}

// verifyCheckpoint checks one checkpoint against this Runner's own bytes. It returns
// the parsed manifest and true only when every check passes. A missing local copy is
// not an error, because another machine may have made the checkpoint.
func (l *LiveSync) verifyCheckpoint(ctx context.Context, cp lineage.Checkpoint, item sessions.Session) (agentstate.Manifest, bool, error) {
	if !lineage.ValidHash(cp.Manifest) || cp.NativeCut.Offset < 0 {
		return agentstate.Manifest{}, false, nil
	}
	if cp.NativeCut.Offset > liveNativeSourceMaxBytes {
		return agentstate.Manifest{}, false, nil
	}
	raw, err := safefs.ReadBounded(ctx, filepath.Join(l.objectDir, cp.Manifest), maxCheckpointMetadataBytes)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errCheckpointObjectTooLarge) {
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
	info, err := os.Lstat(frozen)
	if errors.Is(err, os.ErrNotExist) {
		return agentstate.Manifest{}, false, nil
	}
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	if !info.Mode().IsRegular() || info.Size() != cp.NativeCut.Offset {
		return agentstate.Manifest{}, false, nil
	}
	// Hash and re-derive the frozen cut on the SAME streamed bytes. No full
	// native []byte, Lines or Heads arrays are retained, and no redundant
	// second full-prefix hash of this exact-size object is needed.
	f, err := os.Open(frozen)
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	defer f.Close()
	decode := l.adapters[item.Agent]
	if decode == nil {
		return agentstate.Manifest{}, false, nil
	}
	h := sha256.New()
	stats, err := lineage.ReadTranscriptStats(ctx, io.TeeReader(safefs.NewContextReader(ctx, f), h), decode)
	if err != nil {
		if ctx.Err() != nil {
			return agentstate.Manifest{}, false, ctx.Err()
		}
		return agentstate.Manifest{}, false, nil
	}
	frozenDigest := hex.EncodeToString(h.Sum(nil))
	if frozenDigest != filepath.Base(frozen) || !stats.Complete || stats.Cut != cp.NativeCut || stats.Head != cp.CoversThrough {
		return agentstate.Manifest{}, false, nil
	}
	if err := safefs.Unchanged(f, frozen, info); err != nil {
		return agentstate.Manifest{}, false, err
	}
	proofs, err := livesync.PrefixDigestsForFile(ctx, item.File, []int64{cp.NativeCut.Offset}, maxPrefixVerifyBytes)
	if errors.Is(err, livesync.ErrPrefixShort) {
		return agentstate.Manifest{}, false, nil
	}
	if err != nil {
		return agentstate.Manifest{}, false, err
	}
	if proofs[cp.NativeCut.Offset].SHA256 != frozenDigest {
		return agentstate.Manifest{}, false, nil
	}
	return manifest, true, nil
}

// chargeLive reserves n bytes of the persisted hourly budget. The budget lives in the
// data directory, so a restart cannot reset it. A refused reservation returns
// ErrLiveBudget and nothing is sent.
func (l *LiveSync) chargeLive(n int64) error { return l.reserve(n) }

// errUnitYield means a scheduled unit used its byte allowance between two upload
// requests. It is not a failure: stored parts stay with the Hub, the task keeps its
// state, and the flow continues on its next turn.
var errUnitYield = errors.New("live unit allowance reached")

// now is the clock of budget windows and of the scheduler.
func (l *LiveSync) now() time.Time {
	if l.clock != nil {
		return l.clock()
	}
	return time.Now()
}

// reserve charges n bytes to the persisted window and to the current unit.
func (l *LiveSync) reserve(n int64) error {
	if l.sched.active && l.sched.requests > 0 {
		return errUnitYield
	}
	flow := livesync.FlowID{}
	if l.sched.active {
		flow = l.sched.cur.core()
	}
	// One atomic record commits both hard usage and hierarchical service.
	// Failure never permits a send; no second scheduler-file write follows.
	ok, err := l.egress().Reserve(l.now(), n, l.budgetMax, liveBudgetWindow, flow)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLiveBudget
	}
	if l.sched.active {
		l.sched.requests++
	}
	l.unitSpent += n
	return nil
}

// chargeBlob meters one request of a divisible upload. Once the unit has spent its
// allowance it yields before the next request, so a large object cannot hold the
// worker while other flows wait. Indivisible requests use chargeLive.
func (l *LiveSync) chargeBlob(n int64) error {
	if l.unitLimit > 0 && l.unitSpent >= l.unitLimit {
		return errUnitYield
	}
	return l.reserve(n)
}
