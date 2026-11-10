package app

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

func (l *liveSync) egress() livesync.EgressStore {
	return livesync.EgressStore{Path: l.budget().Path, LegacySchedulerPath: filepath.Join(l.dir, liveSchedFile)}
}

func (l *liveSync) canonicalTaskExists(lineageID string) bool {
	_, err := os.Stat(l.canonicalTaskPath(lineageID))
	// An unreadable saved task must be run and diagnosed, never treated as idle.
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func (l *liveSync) pendingDeltaTasks(lineageID string) bool {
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

func (l *liveSync) flows() []liveFlow {
	return []liveFlow{
		{channel: "canonical", backlog: l.canonicalBacklog, run: func(ctx context.Context, t *liveTurn) error {
			return l.noteRemoteControl(t, l.stepCanonical(ctx, t, 1))
		}},
		{channel: "delta", backlog: l.deltaBacklog, run: func(ctx context.Context, t *liveTurn) error {
			return l.noteRemoteControl(t, l.runDeltaUnit(ctx, t))
		}},
		{channel: "projection", backlog: l.projectionBacklog, run: func(ctx context.Context, t *liveTurn) error {
			return l.noteRemoteControl(t, l.stepProjection(ctx, t))
		}},
	}
}

// remoteControlPause bounds how long this worker stops preparing uploads after the
// Hub refused them because a remote-only controller is attached. The refusal is
// transient, so the pending task stays: the next pass after the window retries it.
const remoteControlPause = 2 * time.Minute

// noteRemoteControl turns a transient remote-control refusal into a quiet skip
// and holds this lineage off for a short window. Returning errUnitYield keeps the
// pass from being logged as a failure while the phone is simply attached.
func (l *liveSync) noteRemoteControl(t *liveTurn, err error) error {
	if err == nil || !errors.Is(err, lineage.ErrRemoteControl) {
		return err
	}
	if t != nil && t.tr != nil {
		t.tr.remotePauseUntil = t.now.Add(remoteControlPause)
	}
	return errUnitYield
}

// remotePaused reports whether a remote-only controller recently suppressed this
// lineage's uploads.
func (t *liveTurn) remotePaused() bool {
	return t.tr != nil && t.tr.remotePauseUntil.After(t.now)
}

func (l *liveSync) canonicalBacklog(t *liveTurn) bool {
	// A remote-only controller has paused backups for this session. Pending work
	// stays on disk and resumes when that controller disconnects.
	if t.remotePaused() {
		return false
	}
	// Old immutable live outboxes still require an exact canonical head.
	// Finish them before our own next canonical request; new prefix-fenced
	// batches need no barrier and remain fully interleavable.
	if l.legacyLiveOutbox(t.s.ID) {
		return false
	}
	return t.tr.canonMore || l.canonicalTaskExists(t.s.ID) ||
		(!t.canonDone && l.deltaDB.Due(t.now, t.tr.deltaChanged, t.tr.deltaDirty))
}

func (l *liveSync) deltaBacklog(t *liveTurn) bool {
	if t.remotePaused() {
		return false
	}
	return l.pendingBaselineTask(t.s.ID) || l.pendingDeltaTasks(t.s.ID) ||
		(t.canonDone && l.deltaDB.Due(t.now, t.tr.deltaChanged, t.tr.deltaDirty))
}

func (l *liveSync) projectionBacklog(t *liveTurn) bool {
	if t.remotePaused() {
		return false
	}
	pending, err := (livesync.ProjectionStore{Dir: l.dir}).HasPending(t.s.ID)
	return err != nil || pending || l.projDB.Due(t.now, t.tr.projChanged, t.tr.projDirty)
}

func (l *liveSync) runDeltaUnit(ctx context.Context, t *liveTurn) error {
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
func (l *liveSync) runUnit(ctx context.Context, t *liveTurn, id liveFlowID, f liveFlow) (int64, error) {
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

func (l *liveSync) runRoundsWithFlows(ctx context.Context, turns []*liveTurn, flows []liveFlow) error {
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
		if errors.Is(err, errLiveBudget) {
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

func (l *liveSync) leasedStates(snap lineage.Snapshot) []lineage.State {
	var states []lineage.State
	for _, s := range snap.States {
		if s.Lease != nil && s.Lease.Runtime == snap.Runtime {
			states = append(states, s)
		}
	}
	sort.Slice(states, func(i, j int) bool { return states[i].ID < states[j].ID })
	return states
}

func (l *liveSync) tick(ctx context.Context) {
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
