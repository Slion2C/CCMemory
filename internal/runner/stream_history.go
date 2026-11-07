package runner

import (
	"context"

	"agentrepo/internal/sessions/lineage"
)

// TranscriptStream visits bounded complete-record windows of a frozen native
// source following from. It returns whole-source stats only after validation
// completes. Production uses this instead of materializing every Line/Head;
// legacy synthetic callbacks remain supported for compatibility.
type TranscriptStream func(context.Context, ProtocolReceipt, lineage.Head, func(lineage.Transcript) error) (lineage.TranscriptStats, error)

func (p *ProtocolRunner) uploadHistoryStream(ctx context.Context, r ProtocolReceipt, state *lineage.State, copy *lineage.Copy, stream TranscriptStream) (lineage.TranscriptStats, error) {
	if stream == nil {
		return lineage.TranscriptStats{}, lineage.ErrUnsupported
	}
	if p.observationYielded(*state) {
		return lineage.TranscriptStats{}, lineage.ErrCheckpointLag
	}
	stats, err := stream(ctx, r, state.HistoryHead, func(window lineage.Transcript) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if state.Lease == nil || state.Lease.Claim != r.Claim || state.Lease.Runtime != p.runtime || state.Lease.CopyID != copy.ID {
			return lineage.ErrFenced
		}
		if _, ok := headIndex(window, state.HistoryHead); !ok {
			return lineage.ErrCheckpointLag
		}
		return p.FlushCanonical(ctx, p.token, p.runtime, state, *copy, window, nil, &CanonicalHooks{MaxRequestBytes: 1 << 20})
	})
	if err != nil {
		return lineage.TranscriptStats{}, err
	}
	if !stats.Complete || !stats.Head.Valid() || state.HistoryHead != stats.Head {
		return lineage.TranscriptStats{}, lineage.ErrCheckpointLag
	}
	return stats, nil
}
