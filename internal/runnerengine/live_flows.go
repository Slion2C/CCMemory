package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// liveTurn is one lineage's state for one pass of the worker. The scheduler may run
// several units against one turn. syncLease runs each step once, in the old order.
type liveTurn struct {
	now   time.Time
	token string
	s     lineage.State
	c     lineage.Copy
	item  sessions.Session
	size  int64
	store livesync.ObjectStore
	tr    *sourceTrack

	beforeP, beforeD liveChannelStatus
	// diag records whether this pass captured cursors for a diagnostic write. An
	// idle pass leaves it false, so a 1s tick does not read cursors or rewrite
	// status-*.json every second.
	diag          bool
	diagnosticErr error
	canonicalErr  error
	projectionErr error
	deltaErr      error
	errs          []error

	// changed records that this pass observed a new native signature.
	changed bool
	// canonDone is set once canonical bodies reached the Hub in this pass. Delta
	// planning and baselines wait for it, as they waited for the full flush before.
	canonDone bool
	// canonicalSettled records that a canonical step finished successfully in this
	// pass. It alone may clear a previously reported canonical error.
	canonicalSettled bool
	// skip marks flows that failed or were blocked in this pass. They are not
	// retried until the next pass, and they never hold up the other flows.
	skip map[string]bool
}

// failChannel records one channel's error without touching the other channels.
func (t *liveTurn) failChannel(err error, slot *error) {
	if err == nil || errors.Is(err, errUnitYield) {
		return
	}
	*slot = err
	t.errs = append(t.errs, err)
}

func (t *liveTurn) failCanonical(err error) { t.failChannel(err, &t.canonicalErr) }
func (t *liveTurn) failDelta(err error)     { t.failChannel(err, &t.deltaErr) }
func (t *liveTurn) failProjection(err error) {
	t.failChannel(err, &t.projectionErr)
}

// ensureDiagnostics captures the pre-pass cursors lazily, just before the first
// unit that can change them. Idle passes never touch the durable cursor files.
func (l *LiveSync) ensureDiagnostics(t *liveTurn) {
	if t.diag {
		return
	}
	t.diag = true
	t.beforeP, t.beforeD, t.diagnosticErr = l.channelSnapshot(t.s.ID, t.size)
	if t.diagnosticErr != nil {
		log.Printf("live diagnostic initial cursor read failed (%s): %v", t.s.ID, t.diagnosticErr)
	}
}

// observeTurn looks at one leased source without sending anything: it finds the
// copy and its native file, notes whether the file changed, and samples companion
// metadata. lookup is the pass-wide source index built by tick; nil makes this
// call take its own snapshot (direct compatibility callers). A nil turn with a
// nil error means the lease names no known copy. A turn returned together with an
// error must still be finished.
const (
	liveMaterializeInterval = 2 * time.Second
	liveMaterializeTimeout  = 5 * time.Second
)

// refreshDerived keeps a materialized Agent transcript (agy, opencode) in step
// with its native store. Live observation stats the derived file, so without
// this the projection only advances on the next directory scan. Failures leave
// the previous valid derived file in place and log once per distinct error.
func (l *LiveSync) refreshDerived(ctx context.Context, now time.Time, item sessions.Session, tr *sourceTrack) {
	if !item.Derived || l.derivedDir == "" || item.Home == "" || item.ID == "" {
		return
	}
	materializer, ok := l.adapters[item.Agent].(sessions.TranscriptMaterializer)
	if !ok {
		return
	}
	current := now
	if current.IsZero() {
		current = time.Now()
	}
	if !tr.materializedAt.IsZero() && current.Sub(tr.materializedAt) < liveMaterializeInterval {
		return
	}
	tr.materializedAt = current
	matCtx, cancel := context.WithTimeout(ctx, liveMaterializeTimeout)
	defer cancel()
	if _, err := materializer.MaterializeSession(matCtx, item.Home, l.derivedRoot(item.Agent, item.Home), item.ID); err != nil {
		if msg := err.Error(); msg != tr.materializeErr {
			tr.materializeErr = msg
			log.Printf("live derived refresh failed (%s/%s): %v", item.Agent, item.ID, err)
		}
		return
	}
	tr.materializeErr = ""
}

func (l *LiveSync) observeTurn(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State, lookup *liveSourceLookup) (*liveTurn, error) {
	var c lineage.Copy
	for _, v := range snap.Copies {
		if v.ID == s.Lease.CopyID {
			c = v
		}
	}
	if c.ID == "" {
		return nil, nil
	}
	var item sessions.Session
	var err error
	if lookup != nil {
		item, err = lookup.find(c)
	} else {
		item, err = l.findSource(ctx, s.Lease.Runtime.DeviceID, c)
	}
	if err != nil {
		return nil, &liveSourceError{err}
	}
	tr := l.trackOf(s.ID)
	l.refreshDerived(ctx, now, item, tr)
	info, err := os.Stat(item.File)
	if err != nil {
		return nil, &liveSourceError{err}
	}
	t := &liveTurn{now: now, token: token, s: s, c: c, item: item, size: info.Size(), skip: map[string]bool{}}
	t.tr = tr
	sig := fmt.Sprintf("%d|%d", info.Size(), info.ModTime().UnixNano())
	if sig != tr.sig {
		tr.sig = sig
		t.changed = true
		// Canonical and delta track the same main-file change. Only the opt-in
		// projection channel records its own change time, so a disabled channel
		// never accumulates durable-looking state.
		tr.canon.mark(now)
		tr.delta.mark(now)
		if l.projectionEnabled {
			tr.proj.mark(now)
		}
		// An observed change is a real event, not an idle tick: capture the
		// pre-pass cursors now so the change is visible in diagnostics even while
		// its debounce is still running.
		l.ensureDiagnostics(t)
	}
	dependencyErr := l.pollDependencies(ctx, now, item, s.ID, tr)
	if err := ctx.Err(); err != nil {
		return t, err
	}
	t.store = l.objectStore(token, c, s.Lease.Runtime.DeviceID, item.RepoKey, s.ID)
	if dependencyErr != nil {
		// A companion-inventory failure on an otherwise idle session is a real
		// diagnostic event. Capture cursors now so finishTurn cannot drop it for
		// want of a diag pass; otherwise the error stays invisible for a whole
		// dependency/diagnostic period.
		l.ensureDiagnostics(t)
	}
	t.failDelta(dependencyErr)
	return t, nil
}

// finishTurn records the per-channel diagnostics. Idle passes capture no cursors
// and write nothing. Diagnostic read or write errors are logged there and never
// veto an acknowledged upload.
func (l *LiveSync) finishTurn(t *liveTurn) {
	if !t.diag || t.diagnosticErr != nil {
		return
	}
	canonicalWork := t.tr.canonMore || t.tr.canon.pending() || l.canonicalTaskExists(t.s.ID)
	l.recordLiveStatus(t.s.ID, liveStatusWrite{
		now: t.now, size: t.size, beforeProjection: t.beforeP, beforeDelta: t.beforeD,
		errors:           liveChannelErrors{canonical: t.canonicalErr, projection: t.projectionErr, delta: t.deltaErr},
		canonicalSettled: t.canonicalSettled, canonicalPendingWork: canonicalWork,
	})
}

// stepDeltaReplay uploads and commits the pending delta tasks of this lineage.
func (l *LiveSync) stepDeltaReplay(ctx context.Context, t *liveTurn) error {
	l.ensureDiagnostics(t)
	err := l.replayDeltas(ctx, t.store, t.token, t.s, t.item.File)
	t.failDelta(err)
	if err != nil {
		if errors.Is(err, errUnitYield) {
			// The replay queued or exhausted an upload allowance; the next wake
			// must re-enter even when no debounce is due.
			t.tr.deltaYielded = true
			return err
		}
		// Keep retrying this lineage on later passes even when the file itself is
		// unchanged; otherwise a durable pending task would only be revisited after
		// the next real edit.
		t.tr.deltaMore = true
		return err
	}
	// Every pending task committed: no prepared continuation remains.
	t.tr.deltaYielded = false
	return nil
}

// stepCanonical sends held-back canonical bodies on the canonical debounce. A
// flush that drained the tail clears the change markers, so later ticks stay
// idle. A flush that left a bounded tail keeps them, so the next unit continues.
func (l *LiveSync) stepCanonical(ctx context.Context, t *liveTurn, maxBatches int) error {
	l.ensureDiagnostics(t)
	err := l.flushCanonical(ctx, t.token, t.s.Lease.Runtime, t.s, t.c, t.item, maxBatches)
	t.failCanonical(err)
	if err != nil {
		if errors.Is(err, errUnitYield) {
			// The canonical read is prepared in the background. Its wake must find
			// this turn active even when the debounce does not name it.
			t.tr.canonYielded = true
		} else {
			t.tr.canonMore = true
		}
		return err
	}
	t.tr.canonYielded = false
	t.canonDone = !t.tr.canonMore
	t.canonicalSettled = true
	if t.canonDone {
		t.tr.canon.clear()
	}
	return nil
}

// stepDeltaPlan plans, uploads and publishes one delta. A pass that left work keeps
// its change time, so the next pass continues it. Nothing left clears the change
// time too, otherwise Due would stay true on every idle tick.
func (l *LiveSync) stepDeltaPlan(ctx context.Context, t *liveTurn) error {
	l.ensureDiagnostics(t)
	err := l.sendDelta(ctx, t.token, t.store, t.s, t.c, t.item)
	if err != nil {
		t.failDelta(err)
		if errors.Is(err, errUnitYield) {
			// sendDelta keeps the previous deltaMore marker across a yielded
			// preparation; the scheduler also needs the explicit yield flag.
			t.tr.deltaYielded = true
			return err
		}
		t.tr.deltaMore = true
		return err
	}
	t.tr.deltaYielded = false
	t.tr.delta.commit(t.tr.deltaMore)
	return nil
}

// stepProjection plans and sends one projection envelope, or replays a pending one.
func (l *LiveSync) stepProjection(ctx context.Context, t *liveTurn) error {
	l.ensureDiagnostics(t)
	tr := t.tr
	previousMore := tr.projMore
	// A projection plan is prepared in the background. Only a completed pass may
	// clear the continuation marker; a yielded pass restores it so the preparation
	// wake is not mistaken for an idle tick.
	tr.projMore = false
	err := l.sendProjection(ctx, t.store, t.token, t.s, t.c, t.item, t.size)
	if err != nil {
		t.failProjection(err)
		if errors.Is(err, errUnitYield) {
			tr.projMore = tr.projMore || previousMore
			tr.projYielded = true
			return err
		}
		tr.projMore = true
		return err
	}
	tr.projYielded = false
	tr.proj.commit(tr.projMore)
	return nil
}

// syncLease observes one leased source, then runs whichever channels are due.
// Pending delta tasks are replayed first, with the same bytes. Canonical history
// follows its own short debounce, while delta planning waits until canonical has
// no unsent tail. It runs every step once with no byte allowance; the scheduler
// in tick uses the same steps as separately metered units.
func (l *LiveSync) syncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	t, err := l.observeTurn(ctx, now, token, snap, s, nil)
	if t != nil {
		defer l.finishTurn(t)
	}
	// A nil turn with a nil error means the lease names no known copy. There is no
	// source to sync, and the steps below would dereference the nil turn.
	if err != nil || t == nil {
		return err
	}
	// Delta, canonical and projection are independent streams. Each failure is
	// collected and the others still run. A pending delta that did not finish
	// blocks a new delta plan, because the plan would start at the same cursor.
	deltaReady := l.stepDeltaReplay(ctx, t) == nil && l.deltaDebounceDue(t)
	canonDue := !l.legacyLiveOutbox(t.s.ID) && l.canonicalWorkDue(t)
	var canonErr error
	if canonDue {
		canonErr = l.stepCanonical(ctx, t, 0)
	}
	if deltaReady && canonErr == nil && l.deltaPlanDue(t) {
		_ = l.stepDeltaPlan(ctx, t)
	}
	if l.projectionDue(t) {
		_ = l.stepProjection(ctx, t)
	}
	return errors.Join(t.errs...)
}
