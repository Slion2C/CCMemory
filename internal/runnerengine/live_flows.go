package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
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
	diagnosticErr    error
	projectionErr    error
	deltaErr         error
	errs             []error

	// canonDone is set once canonical bodies reached the Hub in this pass. Delta
	// planning and baselines wait for it, as they waited for the full flush before.
	canonDone bool
	// skip marks flows that failed or were blocked in this pass. They are not
	// retried until the next pass, and they never hold up the other flows.
	skip map[string]bool
}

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
	tr := l.trackOf(s.ID)
	l.refreshDerived(ctx, now, item, tr)
	info, err := os.Stat(item.File)
	if err != nil {
		return nil, &liveSourceError{err}
	}
	t := &liveTurn{now: now, token: token, s: s, c: c, item: item, size: info.Size(), skip: map[string]bool{}}
	t.beforeP, t.beforeD, t.diagnosticErr = l.channelSnapshot(s.ID, info.Size())
	if t.diagnosticErr != nil {
		log.Printf("live diagnostic initial cursor read failed (%s): %v", s.ID, t.diagnosticErr)
	}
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
	if l.projDB.Due(now, t.tr.projChanged, t.tr.projDirty) {
		_ = l.stepProjection(ctx, t)
	}
	return errors.Join(t.errs...)
}
