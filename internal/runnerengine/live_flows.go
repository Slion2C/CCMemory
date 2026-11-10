package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/runner/livesync"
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
	diagnosticErr    error
	projectionErr    error
	deltaErr         error
	errs             []error

	// canonDone is set once canonical bodies reached the Hub in this pass. Delta
	// planning and baselines wait for it, as they waited for the full flush before.
	canonDone bool
	// active marks a lease whose Agent process this Runner manages right now, so
	// a reader is watching that conversation and projection may use its shorter
	// quiet period. Observation-only leases keep the calmer background policy.
	active bool
	// skip marks flows that failed or were blocked in this pass. They are not
	// retried until the next pass, and they never hold up the other flows.
	skip map[string]bool
}

// managedActive reports whether this Runner started the Agent that owns the
// lease. An initializing run already has its process and a running run is a live
// conversation, so both use the short projection window; anything else is an
// observation-only lease and keeps the background policy.
func managedActive(s lineage.State) bool {
	run, ok := s.Runs[s.CurrentRun]
	if !ok {
		return false
	}
	return run.State == sessions.RunRunning || run.State == "initializing"
}

// projectionDue applies the debounce this lease deserves. The stored projDB is
// the background policy; an active managed run replaces it for this turn only.
func (l *LiveSync) projectionDue(t *liveTurn) bool {
	db := l.projDB
	if db.Quiet <= 0 {
		// A zero debounce would make every change due at once; keep the documented
		// background policy when a caller has not configured one.
		db = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	}
	if t.active {
		db = livesync.ProjectionDebounce(true)
	}
	return db.Due(t.now, t.tr.projChanged, t.tr.projDirty)
}

func (t *liveTurn) failDelta(err error) {
	if err != nil && !errors.Is(err, errUnitYield) {
		t.deltaErr = err
		t.errs = append(t.errs, err)
	}
}

func (t *liveTurn) failProjection(err error) {
	if err != nil && !errors.Is(err, errUnitYield) {
		t.projectionErr = err
		t.errs = append(t.errs, err)
	}
}

// observeTurn looks at one leased source without sending anything: it finds the
// copy and its native file, notes whether the file changed, and samples companion
// metadata. A nil turn with a nil error means the lease names no known copy. A turn
// returned together with an error must still be finished.
func (l *LiveSync) observeTurn(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) (*liveTurn, error) {
	if err := os.MkdirAll(filepath.Join(l.dir, "deltas"), 0o700); err != nil {
		return nil, &liveSourceError{err}
	}
	var c lineage.Copy
	for _, v := range snap.Copies {
		if v.ID == s.Lease.CopyID {
			c = v
		}
	}
	if c.ID == "" {
		return nil, nil
	}
	item, err := l.findSource(ctx, s.Lease.Runtime.DeviceID, c)
	if err != nil {
		return nil, &liveSourceError{err}
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return nil, &liveSourceError{err}
	}
	t := &liveTurn{now: now, token: token, s: s, c: c, item: item, size: info.Size(), skip: map[string]bool{}, active: managedActive(s)}
	t.beforeP, t.beforeD, t.diagnosticErr = l.channelSnapshot(s.ID, info.Size())
	if t.diagnosticErr != nil {
		log.Printf("live diagnostic initial cursor read failed (%s): %v", s.ID, t.diagnosticErr)
	}
	tr := l.trackOf(s.ID)
	t.tr = tr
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
		return t, err
	}
	t.store = l.objectStore(token, c, s.Lease.Runtime.DeviceID, item.RepoKey, s.ID)
	t.failDelta(dependencyErr)
	return t, nil
}

// finishTurn records the per-channel diagnostics. Diagnostic read or write errors
// are logged there and never veto an acknowledged upload.
func (l *LiveSync) finishTurn(t *liveTurn) {
	if t.diagnosticErr == nil {
		l.recordLiveStatus(t.s.ID, t.now, t.size, t.beforeP, t.beforeD, t.projectionErr, t.deltaErr)
	}
}

// stepDeltaReplay uploads and commits the pending delta tasks of this lineage.
func (l *LiveSync) stepDeltaReplay(ctx context.Context, t *liveTurn) error {
	err := l.replayDeltas(ctx, t.store, t.token, t.s, t.item.File)
	t.failDelta(err)
	return err
}

// stepCanonical sends held-back canonical bodies on the same budgeted schedule as
// deltas. maxBatches 0 sends the whole tail; a scheduler passes 1.
func (l *LiveSync) stepCanonical(ctx context.Context, t *liveTurn, maxBatches int) error {
	err := l.flushCanonical(ctx, t.token, t.s.Lease.Runtime, t.s, t.c, t.item, maxBatches)
	t.failDelta(err)
	if err == nil {
		t.canonDone = !t.tr.canonMore
	}
	return err
}

// stepDeltaPlan plans, uploads and publishes one delta. A pass that left work keeps
// its change time, so the next pass continues it. Nothing left clears the change
// time too, otherwise Due would stay true on every idle tick.
func (l *LiveSync) stepDeltaPlan(ctx context.Context, t *liveTurn) error {
	err := l.sendDelta(ctx, t.token, t.store, t.s, t.c, t.item)
	if err != nil {
		t.failDelta(err)
		return err
	}
	t.tr.deltaDirty = time.Time{}
	if !t.tr.deltaMore {
		t.tr.deltaChanged = time.Time{}
	}
	return nil
}

// stepProjection plans and sends one projection envelope, or replays a pending one.
func (l *LiveSync) stepProjection(ctx context.Context, t *liveTurn) error {
	t.tr.projMore = false
	err := l.sendProjection(ctx, t.store, t.token, t.s, t.c, t.item, t.size)
	if err != nil {
		t.failProjection(err)
		return err
	}
	t.tr.projDirty = time.Time{}
	if !t.tr.projMore {
		t.tr.projChanged = time.Time{}
	}
	return nil
}

// syncLease observes one leased source, then runs whichever of projection and
// delta is due. Pending delta tasks are replayed first, with the same bytes. It runs
// every step once with no byte allowance; the scheduler in tick uses the same steps
// as separately metered units.
func (l *LiveSync) syncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	t, err := l.observeTurn(ctx, now, token, snap, s)
	if t != nil {
		defer l.finishTurn(t)
	}
	// A nil turn with a nil error means the lease names no known copy. There is no
	// source to sync, and the steps below would dereference the nil turn.
	if err != nil || t == nil {
		return err
	}
	// Delta and projection are independent streams. Each failure is collected and
	// the other stream still runs. A pending delta that did not finish blocks a new
	// delta plan, because the plan would start at the same cursor. Projection is not
	// blocked by it.
	if l.stepDeltaReplay(ctx, t) == nil && l.deltaDB.Due(now, t.tr.deltaChanged, t.tr.deltaDirty) {
		if l.stepCanonical(ctx, t, 0) == nil {
			_ = l.stepDeltaPlan(ctx, t)
		}
	}
	if l.projectionDue(t) {
		_ = l.stepProjection(ctx, t)
	}
	return errors.Join(t.errs...)
}
