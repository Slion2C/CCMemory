package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

const maxLiveRequestBytes int64 = 1 << 20

// fitProjectionRequest only shapes NEW work, before any task or object is saved.
// The final, stamped manifest and base64 publish envelope both count. Replays
// never enter here: an already published request may only be retried unchanged.
func (l *LiveSync) fitProjectionRequest(ctx context.Context, store livesync.ObjectStore, s lineage.State, c lineage.Copy, item sessions.Session, state livesync.ProjectionState, batch livesync.ProjectionBatch, size int64) (livesync.ProjectionBatch, lineage.Request, error) {
	return l.fitProjectionRequestWithProofs(ctx, store, s, c, item, state, batch, size, nil)
}

func (l *LiveSync) fitProjectionRequestWithProofs(ctx context.Context, store livesync.ObjectStore, s lineage.State, c lineage.Copy, item sessions.Session, state livesync.ProjectionState, batch livesync.ProjectionBatch, size int64, proofs map[int64]livesync.PrefixProof) (livesync.ProjectionBatch, lineage.Request, error) {
	batch.Fence = fenceOf(s)
	identity, originalPrefix, originalEnd := batch.Identity, batch.PrefixSHA256, batch.End.Offset
	q := l.liveRequest(s, c, lineage.KindProjection, batch.BatchID, nil, batch.Rebase, "")
	fenceMode := q.Live.FenceMode
	for {
		if err := ctx.Err(); err != nil {
			return batch, q, err
		}
		manifest, err := batch.Marshal()
		if err != nil {
			return batch, q, err
		}
		q.Live = lineage.NewLivePublish(lineage.KindProjection, batch.BatchID, manifest, batch.Rebase, "")
		q.Live.FenceMode = fenceMode
		cost, wireSize, reservationErr := projectionReservationCost(store, q, manifest)
		var partCapacity *livesync.BudgetCapacityError
		if reservationErr != nil && !errors.As(reservationErr, &partCapacity) {
			return batch, q, reservationErr
		}
		if reservationErr == nil && int64(len(manifest)) <= maxProjectionManifestBytes && wireSize <= maxLiveRequestBytes && cost <= l.budgetMax {
			if batch.End.Offset != originalEnd {
				// The sizing placeholder is fixed-width. Hash the chosen native cut
				// only once, after fitting, rather than rehashing the whole prefix
				// for every smaller candidate. No placeholder ever leaves this helper.
				if proof, ok := proofs[batch.End.Offset]; ok && lineage.ValidHash(proof.SHA256) {
					batch.PrefixSHA256 = proof.SHA256
				} else {
					if proofs != nil {
						return batch, q, fmt.Errorf("projection cut lacks its prepared exact-byte proof")
					}
					prefix, _, err := livesync.PrefixDigest(ctx, item.File, batch.End.Offset, maxPrefixVerifyBytes)
					if err != nil {
						return batch, q, err
					}
					batch.PrefixSHA256 = prefix
				}
				manifest, err = batch.Marshal()
				if err != nil {
					return batch, q, err
				}
				q.Live = lineage.NewLivePublish(lineage.KindProjection, batch.BatchID, manifest, batch.Rebase, "")
				q.Live.FenceMode = fenceMode
			}
			return batch, q, nil
		}
		if len(batch.Records) == 0 || (len(batch.Records) == 1 && batch.Records[0].Omitted) {
			if reservationErr != nil {
				return batch, q, reservationErr
			}
			if cost > l.budgetMax {
				return batch, q, &livesync.BudgetCapacityError{Requested: cost, Limit: l.budgetMax}
			}
			return batch, q, fmt.Errorf("projection envelope exceeds Hub request limits")
		}
		n := max(1, len(batch.Records)/2)
		records := make([]livesync.SourceRecord, n)
		for i, record := range batch.Records[:n] {
			records[i] = livesync.SourceRecord{Offset: record.Offset, EndOffset: record.EndOffset, RawHash: record.RawHash, Omitted: record.Omitted, Messages: record.Messages}
		}
		if len(batch.Records) == 1 {
			// Projection is explicitly history-only. A single long record may
			// retain its position/hash without text; canonical records never do.
			records[0].Messages, records[0].Omitted = nil, true
		}
		next, err := livesync.PlanProjectionChecked(state, batch.FileHead, !batch.Rebase, size, records, nil)
		if err != nil {
			return batch, q, err
		}
		next.Fence, next.Identity = batch.Fence, identity
		next.PrefixSHA256 = originalPrefix
		if next.End.Offset != originalEnd {
			next.PrefixSHA256 = strings.Repeat("0", 64)
		}
		batch = next
	}
}

// Scheduled uploads fit the largest single request, not an aggregate cycle:
// object ACKs and Blob cursors now persist across the publish boundary, so the
// cycle can legally span windows. Unlimited compatibility callers retain their
// conservative complete-cycle estimate.
func projectionReservationCost(store livesync.ObjectStore, q lineage.Request, manifest []byte) (int64, int64, error) {
	wire, err := json.Marshal(q)
	if err != nil {
		return 0, 0, err
	}
	wireSize := int64(len(wire))
	stepped := false
	if blob, ok := store.(*LiveBlobStore); ok {
		stepped = blob.scheduled != nil && blob.scheduled()
	} else if budgeted, ok := store.(*budgetedStore); ok {
		stepped = budgeted.scheduled != nil && budgeted.scheduled()
	}
	cost := int64(len(manifest)) + wireSize
	if stepped {
		cost = max(int64(len(manifest)), wireSize)
	}
	if blob, ok := store.(*LiveBlobStore); ok {
		meta, err := blob.PlanMeta(livesync.ProjectionKind, int64(len(manifest)))
		var capacity *livesync.BudgetCapacityError
		if stepped && errors.As(err, &capacity) {
			meta, err = blob.DedupeProbeMeta(livesync.ProjectionKind, int64(len(manifest)))
		}
		if err != nil {
			return cost, wireSize, err
		}
		initSize, err := meta.InitRequestSize(q.Live.Object.SHA256, int64(len(manifest)))
		if err != nil {
			return 0, 0, err
		}
		if stepped {
			cost = max(wireSize, initSize, min(meta.PartSize, int64(len(manifest))), 2)
		} else {
			cost += initSize + 2 // complete request body is {}.
		}
	}
	return cost, wireSize, nil
}
