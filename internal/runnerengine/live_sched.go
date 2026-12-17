package runnerengine

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions/lineage"
)

// Scheduling is at request-attempt boundaries. The single egress record owns
// both the hard window usage and hierarchical service counters; a reservation
// commits them together before any request leaves. There is no hourly credit
// grant or independent scheduler clock. Bootstrap shares its lineage's delta
// channel rather than obtaining an extra root-level share.
//
// Equal root service is selected first, then equal channel service within that
// root. Fairness is over conservatively reserved body bytes, not useful ACKed
// bytes, HTTP/TLS traffic or wall-clock delivery deadlines. A legal selected
// request that cannot fit the remainder protects its next-window position.
const (
	liveRoundsPerTick = 3
	liveUnitsPerTurn  = 2
	liveMinUnitBytes  = int64(4 << 10)
	liveMaxUnitBytes  = int64(256 << 10)
	liveSchedFile     = "scheduler.json" // migration input, never written again
)

type liveFlowID struct{ lineage, channel string }

func (id liveFlowID) core() livesync.FlowID {
	return livesync.FlowID{Lineage: id.lineage, Channel: id.channel}
}

type liveScheduler struct {
	cur      liveFlowID
	active   bool
	requests int
}

type liveFlow struct {
	channel string
	backlog func(*liveTurn) bool
	run     func(context.Context, *liveTurn) error
}

func (l *LiveSync) egress() livesync.EgressStore {
	return livesync.EgressStore{Path: l.budget().Path, LegacySchedulerPath: filepath.Join(l.dir, liveSchedFile)}
}

func (l *LiveSync) canonicalTaskExists(lineageID string) bool {
	_, err := os.Stat(l.canonicalTaskPath(lineageID))
	// An unreadable saved task must be run and diagnosed, never treated as idle.
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func (l *LiveSync) pendingDeltaTasks(lineageID string) bool {
	pending, _, err := l.deltaFacts(lineageID)
	// An unreadable task set must run and diagnose, never be treated as idle.
	return err != nil || pending
}

func (l *LiveSync) flows() []liveFlow {
	flows := []liveFlow{
		{channel: "canonical", backlog: l.canonicalBacklog, run: func(ctx context.Context, t *liveTurn) error { return l.stepCanonical(ctx, t, 1) }},
		{channel: "delta", backlog: l.deltaBacklog, run: l.runDeltaUnit},
	}
	// Projection is opt-in: the Hub conversation view reads canonical history, so
	// a default Runner must not read, sanitize, upload or store a second copy.
	if l.projectionEnabled {
		flows = append(flows, liveFlow{channel: "projection", backlog: l.projectionBacklog, run: l.stepProjection})
	}
	return flows
}

// canonicalPending reports canonical record bodies that have not reached the Hub
// yet. Delta planning and baselines wait for that tail.
func (l *LiveSync) canonicalPending(t *liveTurn) bool {
	return t.tr.canonMore || t.tr.canon.pending() || l.canonicalTaskExists(t.s.ID)
}

// canonicalDue reports canonical bodies that must be sent now: a bounded tail
// left by an earlier unit, a persisted task, or the canonical quiet period.
func (l *LiveSync) canonicalDue(t *liveTurn) bool {
	return t.tr.canonMore || l.canonicalTaskExists(t.s.ID) || t.tr.canon.due(l.canonDB, t.now)
}

// canonicalBarrierDue forces canonical history before a due delta, so a new delta
// plan never observes a Hub head that misses the canonical tail.
func (l *LiveSync) canonicalBarrierDue(t *liveTurn) bool {
	return !t.canonDone && t.tr.canon.pending() && t.tr.delta.due(l.deltaDB, t.now)
}

// deltaDebounceDue reports that the delta quiet period elapsed. Planning may
// still wait for canonical, so the barrier is checked separately.
func (l *LiveSync) deltaDebounceDue(t *liveTurn) bool {
	return t.tr.delta.due(l.deltaDB, t.now)
}

// deltaPlanDue reports that a new delta plan may start: its own debounce expired
// and canonical history has no unsent tail left.
func (l *LiveSync) deltaPlanDue(t *liveTurn) bool {
	return l.deltaDebounceDue(t) && (t.canonDone || !l.canonicalPending(t))
}

// projectionDue reports the opt-in projection debounce. The scheduling predicate
// adds the persisted pending envelope, which may replay before any debounce.
func (l *LiveSync) projectionDue(t *liveTurn) bool {
	return l.projectionEnabled && t.tr.proj.due(l.projDB, t.now)
}

// canonicalWorkDue reports either canonical trigger: the channel's own debounce
// task/tail, or a due delta that must not overtake unsent canonical records.
func (l *LiveSync) canonicalWorkDue(t *liveTurn) bool {
	return l.canonicalDue(t) || l.canonicalBarrierDue(t)
}

func (l *LiveSync) canonicalBacklog(t *liveTurn) bool {
	// Old immutable live outboxes still require an exact canonical head.
	// Finish them before our own next canonical request; new prefix-fenced
	// batches need no barrier and remain fully interleavable.
	if l.legacyLiveOutbox(t.s.ID) {
		return false
	}
	return l.canonicalWorkDue(t)
}

func (l *LiveSync) deltaBacklog(t *liveTurn) bool {
	return l.pendingBaselineTask(t.s.ID) || l.pendingDeltaTasks(t.s.ID) || l.deltaPlanDue(t)
}

func (l *LiveSync) projectionBacklog(t *liveTurn) bool {
	if !l.projectionEnabled {
		return false
	}
	pending, err := (livesync.ProjectionStore{Dir: l.dir}).HasPending(t.s.ID)
	return err != nil || pending || l.projectionDue(t)
}

func (l *LiveSync) runDeltaUnit(ctx context.Context, t *liveTurn) error {
	l.ensureDiagnostics(t)
	if l.pendingBaselineTask(t.s.ID) {
		err := l.captureBaseline(ctx, t.token, t.s, t.c, t.item)
		t.failDelta(err)
		if err != nil {
			if errors.Is(err, errUnitYield) {
				// The resumed task queued a background preparation. The wake that
				// follows must re-enter the scheduler even though no debounce is due.
				t.tr.deltaYielded = true
			} else {
				t.tr.deltaMore = true
			}
			return err
		}
		// A committed baseline owns the whole source now: no continuation is left.
		t.tr.deltaMore, t.tr.deltaYielded = false, false
		return nil
	}
	if l.pendingDeltaTasks(t.s.ID) {
		return l.stepDeltaReplay(ctx, t)
	}
	return l.stepDeltaPlan(ctx, t)
}

// A unit may prepare work locally but can reserve at most one request attempt.
// The byte soft limit is still useful to fit NEW canonical batches; it does not
// alter persisted requests or server-owned Blob parts.
func (l *LiveSync) runUnit(ctx context.Context, t *liveTurn, id liveFlowID, f liveFlow) (int64, error) {
	l.unitLimit, l.unitSpent = liveMaxUnitBytes, 0
	l.sched.cur, l.sched.active, l.sched.requests = id, true, 0
	defer func() { l.unitLimit, l.sched.active, l.sched.requests = 0, false, 0 }()
	err := f.run(ctx, t)
	if errors.Is(err, errUnitYield) {
		err = nil
	}
	return l.unitSpent, err
}

type liveSlot struct {
	t  *liveTurn
	f  liveFlow
	id liveFlowID
}

// Rebuild eligibility after every unit: finishing canonical may make delta
// ready, and an error in one channel must not suppress its siblings.
func readyLiveSlots(turns []*liveTurn, flows []liveFlow) ([]liveSlot, []livesync.FlowID) {
	var slots []liveSlot
	var ready []livesync.FlowID
	for _, t := range turns {
		if t == nil || t.store == nil {
			continue
		}
		for _, f := range flows {
			if t.skip[f.channel] || !f.backlog(t) {
				continue
			}
			id := liveFlowID{t.s.ID, f.channel}
			slots = append(slots, liveSlot{t: t, f: f, id: id})
			ready = append(ready, id.core())
		}
	}
	return slots, ready
}

func (l *LiveSync) runRoundsWithFlows(ctx context.Context, turns []*liveTurn, flows []liveFlow) error {
	// The cap bounds local work even when a buggy flow reports backlog but
	// sends nothing. It is a per-tick work cap, not a bandwidth fairness clock.
	limit := liveRoundsPerTick * liveUnitsPerTurn * max(1, len(turns)*len(flows))
	for units := 0; units < limit && ctx.Err() == nil; units++ {
		slots, ready := readyLiveSlots(turns, flows)
		if len(ready) == 0 {
			return nil
		}
		chosen, ok, err := l.egress().Select(l.now(), l.budgetMax, liveBudgetWindow, ready)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		var selected *liveSlot
		for i := range slots {
			if slots[i].id.core() == chosen {
				selected = &slots[i]
				break
			}
		}
		if selected == nil {
			return errors.New("egress selected a flow outside the ready set")
		}
		spent, err := l.runUnit(ctx, selected.t, selected.id, selected.f)
		if errors.Is(err, ErrLiveBudget) {
			// Do not drop this flow from eligibility and fill the remainder
			// with small packets: that would defeat next-window protection.
			return nil
		}
		if err != nil || spent == 0 {
			selected.t.skip[selected.f.channel] = true
		}
	}
	return ctx.Err()
}

// turnActive reports that this pass may do durable work. A turn with no new
// native signature, no retry marker, no yielded preparation and no in-memory
// debounce deadline is skipped before any flow runs, so a one-second idle tick
// stays memory-only: no cursor or task file reads and no status rewrite. Persisted
// tasks from an older process are discovered on the first pass, whose signature is
// always new. A pass that queued a background preparation and yielded must stay
// active even with the same signature and no due debounce: its preparation wake is
// the only event that will consume the prepared work before a whole DeltaInterval.
func (l *LiveSync) turnActive(t *liveTurn) bool {
	tr := t.tr
	if t.changed || tr.canonMore || tr.deltaMore || tr.projMore {
		return true
	}
	if tr.canonYielded || tr.deltaYielded || tr.projYielded {
		return true
	}
	return tr.canon.due(l.canonDB, t.now) || tr.delta.due(l.deltaDB, t.now) || l.projectionDue(t)
}

func (l *LiveSync) leasedStates(snap lineage.Snapshot) []lineage.State {
	var states []lineage.State
	for _, s := range snap.States {
		if s.Lease != nil && s.Lease.Runtime == snap.Runtime {
			if !l.autoListen && s.Lease.Mode == "observed" {
				continue
			}
			states = append(states, s)
		}
	}
	sort.Slice(states, func(i, j int) bool { return states[i].ID < states[j].ID })
	return states
}

func (l *LiveSync) tick(ctx context.Context) {
	if l.tickHook != nil {
		l.tickHook()
	}
	// Durable task facts belong to this pass only; a mutation below invalidates
	// the affected lineage, and the next pass reloads the directory.
	l.beginTaskTick()
	offer := l.offer.Get()
	if !offer.Valid || ctx.Err() != nil {
		return
	}
	token, snap := offer.Token, offer.Snapshot
	now := l.now()
	states := l.leasedStates(snap)
	turns := make([]*liveTurn, 0, len(states))
	byLineage := make(map[string]*liveTurn, len(states))
	// One source snapshot per pass, indexed by NativeKey: every leased copy is
	// resolved from memory instead of re-walking the native homes and
	// EvalSymlinks per lineage on every one-second tick.
	var lookup *liveSourceLookup
	if len(states) > 0 {
		lookup = l.sourceLookup(ctx, snap.Runtime.DeviceID)
	}
	for _, s := range states {
		if ctx.Err() != nil {
			return
		}
		t, err := l.observeTurn(ctx, now, token, snap, s, lookup)
		var sourceErr *liveSourceError
		if errors.As(err, &sourceErr) {
			log.Printf("live source unavailable (%s): %v", s.ID, sourceErr)
		}
		if t != nil {
			byLineage[s.ID] = t
			if l.turnActive(t) {
				turns = append(turns, t)
			}
		}
	}
	if err := l.runRoundsWithFlows(ctx, turns, l.flows()); err != nil {
		l.logPause("调度", err)
	} else {
		l.logResume("调度")
	}
	// Reclaim local artifacts before the diagnostic writes: the pass has already
	// persisted this tick's tasks, so anything a scheduled unit saved is in the
	// reference set.
	l.collectLocalGarbage(ctx, now)
	for _, s := range states {
		if t := byLineage[s.ID]; t != nil {
			l.finishTurn(t)
		}
		reportCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		l.reportDiagnostic(reportCtx, now, token, s)
		cancel()
	}
}

// collectLocalGarbage reclaims local live artifacts that no pending work can
// still use. It runs on the worker goroutine, so no scheduled unit is
// concurrently reading the cursor or staged directories. The cadence is
// deliberately much slower than a tick; a failure only pauses the pass, because
// these are cache-like files and a missing reclaim never blocks an upload.
func (l *LiveSync) collectLocalGarbage(ctx context.Context, now time.Time) {
	if now.Before(l.gcNext) {
		return
	}
	l.gcNext = now.Add(liveGCCadence)
	if err := ctx.Err(); err != nil {
		return
	}
	staged, err := (livesync.TaskStore{Dir: l.deltaTaskDir()}).CollectStagedDependencyObjects(ctx, now, liveGCStagedAge)
	if err != nil {
		log.Printf("live 依赖暂存回收暂缓：%v", err)
	} else if staged > 0 {
		log.Printf("live 已回收无引用依赖暂存：%d", staged)
	}
	cursors, err := (livesync.BlobCursorStore{Dir: filepath.Join(l.dir, "blob-cursors")}).CollectFinished(ctx, now)
	if err != nil {
		log.Printf("live 上传游标回收暂缓：%v", err)
		return
	}
	if cursors.BlobCursors > 0 {
		log.Printf("live 已回收完成/过期上传游标：%d（限流记录 %d）", cursors.BlobCursors, cursors.BlobRetryRecords)
	}
}
