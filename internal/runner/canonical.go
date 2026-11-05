package runner

import (
	"context"
	"encoding/json"
	"fmt"

	"agentrepo/internal/sessions/lineage"
)

// deferredMetadata keeps lease authority current without any record body. With
// no lease it registers at the Hub head, so the claim does not depend on the
// local tail. An owned lease gets a heartbeat. Local records wait for
// FlushCanonical.
func (p *ProtocolRunner) deferredMetadata(ctx context.Context, s *lineage.State, c *lineage.Copy) error {
	if s.Lease == nil {
		res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: s.HistoryHead, LocalHead: s.HistoryHead, WantLease: true})
		if err != nil {
			return err
		}
		if res.State != nil {
			*s = *res.State
		}
		return nil
	}
	if s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID {
		return nil
	}
	res, err := p.action(ctx, lineage.Request{Action: "observer.heartbeat", LineageID: s.ID, Copy: *c, Claim: s.Lease.Claim})
	if err != nil {
		return err
	}
	if res.State != nil {
		*s = *res.State
	}
	return nil
}

// CanonicalHooks let the caller make each batch durable. Plan runs before the
// request is sent, with the full request including its record lines. Acked runs
// after the Hub confirmed it. A restart replays the Plan-ed request byte for
// byte, and only Acked may discard it.
type CanonicalHooks struct {
	Plan  func(lineage.Request) error
	Acked func(lineage.Request) error
}

// FlushCanonical sends the canonical record tail that DeferBodies held back. It
// runs off the Step path with the token and runtime passed in, so it never reads
// fields that Step writes.
//
// Each batch is charged to the caller's budget before it is sent. A refused
// charge stops the flush with nothing sent. A lost ACK leaves the head unchanged.
// The next flush rebuilds the same batch, with the same expectedHead and batch
// ID, and the Hub's receipt makes the retry idempotent. The Hub's lease and epoch
// checks reject a flush that comes from an old lease.
func (p *ProtocolRunner) FlushCanonical(ctx context.Context, token string, runtime lineage.Runtime, s *lineage.State, c lineage.Copy, scan lineage.Transcript, charge func(int64) error, hooks *CanonicalHooks) error {
	if s.Lease == nil || s.Lease.Runtime != runtime || s.Lease.CopyID != c.ID || (s.Lease.Mode != "observed" && s.Lease.Mode != "managed") {
		return lineage.ErrFenced
	}
	if len(scan.Heads) == 0 || !scan.Complete {
		return lineage.ErrCheckpointLag
	}
	// Heads[0] is the head after scan.Base.Records records. Every index below is relative to
	// that base. A zero Base is a full transcript, so the arithmetic is unchanged for it.
	base := scan.Base.Records
	rel := s.HistoryHead.Records - base
	if rel < 0 || rel >= int64(len(scan.Heads)) || scan.Heads[rel] != s.HistoryHead {
		// A diverged local tail is a fork decision, which Step owns. A head below the base
		// is not covered by this transcript at all.
		return lineage.ErrConflict
	}
	local := scan.Heads[len(scan.Heads)-1]
	for s.HistoryHead.Records < local.Records {
		start := s.HistoryHead.Records
		end := start
		size := 0
		for end < local.Records && end-start < 256 && size+len(scan.Lines[end-base]) <= 512*1024 {
			size += len(scan.Lines[end-base])
			end++
		}
		if end == start {
			return fmt.Errorf("protocol record exceeds batch limit")
		}
		q := lineage.Request{
			Version: lineage.Version, Action: "history.batch", RequestID: protocolID(), LineageID: s.ID,
			Runtime: runtime, Copy: c, Claim: s.Lease.Claim,
			ExpectedHead: s.HistoryHead, ResultingHead: scan.Heads[end-base], Lines: scan.Lines[start-base : end-base],
		}
		q.BatchID = digestID(q.Claim.LeaseID, q.ExpectedHead.Hash, q.ResultingHead.Hash)
		// Charge the exact bytes the Hub receives: the JSON request body, not just the
		// record lines. JSON escaping and the envelope both count.
		if charge != nil {
			wire, err := json.Marshal(q)
			if err != nil {
				return err
			}
			if err := charge(int64(len(wire))); err != nil {
				return err
			}
		}
		if hooks != nil && hooks.Plan != nil {
			if err := hooks.Plan(q); err != nil {
				return err
			}
		}
		res, err := p.Transport.ProtocolAction(ctx, token, q)
		if err != nil {
			return err
		}
		if res.State == nil {
			return lineage.ErrConflict
		}
		*s = *res.State
		if hooks != nil && hooks.Acked != nil {
			if err := hooks.Acked(q); err != nil {
				return err
			}
		}
	}
	return nil
}
