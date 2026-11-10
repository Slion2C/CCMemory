package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// baselineFence reads the lease from the Hub. It fails when the claim is no longer
// the task's claim, or when the fence (epoch, runtime generation, head) moved in a
// way that cannot continue. The returned state is the Hub's view at this read.
func (l *LiveSync) baselineFence(ctx context.Context, token string, t *baselineTask) (lineage.State, error) {
	snap, err := l.snapshots.ProtocolSnapshot(ctx, token)
	if err != nil {
		return lineage.State{}, err
	}
	for i := range snap.States {
		cur := snap.States[i]
		if cur.ID != t.LineageID {
			continue
		}
		if cur.Lease == nil || cur.Lease.Claim != t.Claim {
			return lineage.State{}, livesync.ErrFenceChanged
		}
		if err := livesync.CheckFence(t.Fence, fenceOf(cur)); err != nil {
			return lineage.State{}, err
		}
		return cur, nil
	}
	return lineage.State{}, livesync.ErrFenceChanged
}

// reconcileBaseline reports whether the Hub already stores the exact candidate
// package. The check reads state only and sends nothing.
func (l *LiveSync) reconcileBaseline(ctx context.Context, token string, t *baselineTask) (lineage.Checkpoint, bool, error) {
	snap, err := l.snapshots.ProtocolSnapshot(ctx, token)
	if err != nil {
		return lineage.Checkpoint{}, false, err
	}
	for i := range snap.States {
		if snap.States[i].ID != t.LineageID {
			continue
		}
		stored, err := l.confirmedBaselineCheckpoint(ctx, token, t.LineageID, t.Checkpoint, lineage.Result{State: &snap.States[i]})
		return stored, err == nil, nil
	}
	return lineage.Checkpoint{}, false, nil
}

// baselineAuthorityLost retires the task for a fence failure. Any other error is
// returned unchanged, so the task stays and the step is retried.
func (l *LiveSync) baselineAuthorityLost(ctx context.Context, token string, t *baselineTask, cause error) error {
	if !(errors.Is(cause, livesync.ErrFenceChanged) || errors.Is(cause, livesync.ErrHeadRegressed) || errors.Is(cause, lineage.ErrFenced)) {
		return cause
	}
	return l.retireBaseline(ctx, token, t, cause)
}

// putBaseline sends the frozen checkpoint.put once its objects are acknowledged.
// The put is saved before its first send. Its bytes are replayed unchanged until
// the Hub's stored package is confirmed.
func (l *LiveSync) putBaseline(ctx context.Context, token string, t *baselineTask, item sessions.Session) error {
	cur, err := l.baselineFence(ctx, token, t)
	if err != nil {
		return l.baselineAuthorityLost(ctx, token, t, err)
	}
	// The request is saved before anything else in this step. Every confirmed task
	// therefore carries the request that the Hub was asked to store.
	if t.Put == nil {
		q := lineage.Request{
			Version: lineage.Version, Action: "checkpoint.put", RequestID: newRequestID(), LineageID: t.LineageID,
			Runtime: t.Claim.Runtime, Copy: t.Copy, Claim: t.Claim, Checkpoint: &t.Checkpoint,
		}
		raw, err := json.Marshal(q)
		if err != nil {
			return err
		}
		t.Put, t.State = raw, baselinePutFrozen
		if err := l.saveBaselineTask(t); err != nil {
			return err
		}
	}
	// A put whose answer was lost may still have stored the exact package. The stored
	// package is authoritative, so it is confirmed without sending again.
	if stored, err := l.confirmedBaselineCheckpoint(ctx, token, t.LineageID, t.Checkpoint, lineage.Result{State: &cur}); err == nil {
		return l.confirmBaseline(ctx, t, stored, item)
	}
	cut := t.Checkpoint.CoversThrough
	switch {
	case cur.HistoryHead.Records < cut.Records:
		// The Hub has not received the frozen cut yet. Canonical bodies catch up on
		// their own schedule.
		l.trackOf(t.LineageID).canonMore = true
		return fmt.Errorf("%w：Hub 历史 %d 条，冻结切点 %d 条", lineage.ErrCheckpointLag, cur.HistoryHead.Records, cut.Records)
	case cur.HistoryHead.Records == cut.Records && cur.HistoryHead != cut:
		return l.refuseBaseline(t, errors.New("冻结切点与 Hub 历史分叉"))
	}
	q, err := decodeBaselinePut(t.Put)
	if err != nil {
		return err
	}
	// The full serialized request is charged before it is sent.
	if err := l.chargeLive(int64(len(t.Put))); err != nil {
		return err
	}
	result, err := l.protocol.Transport.ProtocolAction(ctx, token, q)
	if err != nil {
		return l.baselinePutFailed(ctx, token, t, item, err)
	}
	stored, err := l.confirmedBaselineCheckpoint(ctx, token, t.LineageID, t.Checkpoint, result)
	if err != nil {
		// ErrCheckpointReceipt is transient. The task stays, and the same request is
		// replayed later.
		return err
	}
	return l.confirmBaseline(ctx, t, stored, item)
}

// baselinePutFailed classifies a put failure. A fence failure retires the task.
// A content refusal is final only when the Hub does not store the exact package.
// Anything else keeps the task for a replay.
func (l *LiveSync) baselinePutFailed(ctx context.Context, token string, t *baselineTask, item sessions.Session, err error) error {
	switch {
	case errors.Is(err, lineage.ErrFenced):
		return l.baselineAuthorityLost(ctx, token, t, err)
	case errors.Is(err, lineage.ErrConflict):
		// A lost answer can hide a stored package, so the Hub is read before a refusal.
		stored, present, rerr := l.reconcileBaseline(ctx, token, t)
		if rerr != nil {
			return rerr
		}
		if present {
			return l.confirmBaseline(ctx, t, stored, item)
		}
		return l.refuseBaseline(t, err)
	case errors.Is(err, lineage.ErrCheckpointLag):
		l.trackOf(t.LineageID).canonMore = true
		return err
	default:
		return err
	}
}

// confirmBaseline takes the candidate ledger from the preparation of the Hub's
// stored package. A pending preparation yields without any state change. The
// completed ledger is saved with the stored package before the cursor moves.
func (l *LiveSync) confirmBaseline(ctx context.Context, t *baselineTask, stored lineage.Checkpoint, item sessions.Session) error {
	ledger, err := l.preparedBaselineLedger(ctx, t, stored, item)
	if err != nil {
		return err
	}
	stored = cloneBaselineCheckpoint(stored)
	t.Stored, t.Ledger, t.State, t.Note = &stored, &ledger, baselineConfirmed, ""
	if err := l.saveBaselineTask(t); err != nil {
		return err
	}
	return l.commitBaseline(t)
}

// readBaselineManifest reads the private manifest under its digest. The read is
// bounded by maxCheckpointMetadataBytes before the buffer is allocated.
func (l *LiveSync) readBaselineManifest(ctx context.Context, digest string) (agentstate.Manifest, error) {
	raw, err := safefs.ReadBounded(ctx, l.objectPath(digest), maxCheckpointMetadataBytes)
	if err != nil {
		return agentstate.Manifest{}, err
	}
	if sha256Hex(raw) != digest {
		return agentstate.Manifest{}, errors.New("基线清单摘要不一致")
	}
	return l.engine.ReadManifest(raw)
}
