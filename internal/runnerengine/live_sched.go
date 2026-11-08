package runnerengine

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"agentrepo/internal/runner/livesync"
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
	tasks, err := livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}.Load()
	if err != nil {
		return true
	}
	for _, task := range tasks {
		if task.SourceKey == lineageID {
			return true
		}
	}
	return false
}

func (l *LiveSync) flows() []liveFlow {
	return []liveFlow{
		{channel: "canonical", backlog: l.canonicalBacklog, run: func(ctx context.Context, t *liveTurn) error { return l.stepCanonical(ctx, t, 1) }},
		{channel: "delta", backlog: l.deltaBacklog, run: l.runDeltaUnit},
		{channel: "projection", backlog: l.projectionBacklog, run: l.stepProjection},
	}
}

func (l *LiveSync) canonicalBacklog(t *liveTurn) bool {
	// Old immutable live outboxes still require an exact canonical head.
	// Finish them before our own next canonical request; new prefix-fenced
	// batches need no barrier and remain fully interleavable.
	if l.legacyLiveOutbox(t.s.ID) {
		return false
	}
	return t.tr.canonMore || l.canonicalTaskExists(t.s.ID) ||
		(!t.canonDone && l.deltaDB.Due(t.now, t.tr.deltaChanged, t.tr.deltaDirty))
}

func (l *LiveSync) deltaBacklog(t *liveTurn) bool {
	return l.pendingBaselineTask(t.s.ID) || l.pendingDeltaTasks(t.s.ID) ||
		(t.canonDone && l.deltaDB.Due(t.now, t.tr.deltaChanged, t.tr.deltaDirty))
}

func (l *LiveSync) projectionBacklog(t *liveTurn) bool {
	pending, err := (livesync.ProjectionStore{Dir: l.dir}).HasPending(t.s.ID)
	return err != nil || pending || l.projDB.Due(t.now, t.tr.projChanged, t.tr.projDirty)
}

func (l *LiveSync) runDeltaUnit(ctx context.Context, t *liveTurn) error {
	if l.pendingBaselineTask(t.s.ID) {
		err := l.captureBaseline(ctx, t.token, t.s, t.c, t.item)
		t.failDelta(err)
		return err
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

func (l *LiveSync) leasedStates(snap lineage.Snapshot) []lineage.State {
	var states []lineage.State
	for _, s := range snap.States {
		if s.Lease != nil && s.Lease.Runtime == snap.Runtime {
			states = append(states, s)
		}
	}
	sort.Slice(states, func(i, j int) bool { return states[i].ID < states[j].ID })
	return states
}

func (l *LiveSync) tick(ctx context.Context) {
	l.mu.Lock()
	token, snap, ok := l.token, l.snap, l.hasSnap
	l.mu.Unlock()
	if !ok || ctx.Err() != nil {
		return
	}
	now := l.now()
	states := l.leasedStates(snap)
	turns := make([]*liveTurn, 0, len(states))
	byLineage := make(map[string]*liveTurn, len(states))
	for _, s := range states {
		if ctx.Err() != nil {
			return
		}
		t, err := l.observeTurn(ctx, now, token, snap, s)
		var sourceErr *liveSourceError
		if errors.As(err, &sourceErr) {
			log.Printf("live source unavailable (%s): %v", s.ID, sourceErr)
		}
		if t != nil {
			turns = append(turns, t)
			byLineage[s.ID] = t
		}
	}
	if err := l.runRoundsWithFlows(ctx, turns, l.flows()); err != nil {
		l.logPause("调度", err)
	} else {
		l.logResume("调度")
	}
	for _, s := range states {
		if t := byLineage[s.ID]; t != nil {
			l.finishTurn(t)
		}
		reportCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		l.reportDiagnostic(reportCtx, now, token, s)
		cancel()
	}
}
