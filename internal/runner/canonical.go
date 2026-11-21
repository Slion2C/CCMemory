package runner

import (
	"context"
	"encoding/json"
	"errors"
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
			p.noteLeaseState(*s)
		}
		return nil
	}
	if s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID {
		return nil
	}
	if !p.leaseRenewalDue(*s.Lease) {
		return nil
	}
	res, err := p.action(ctx, lineage.Request{Action: "observer.heartbeat", LineageID: s.ID, Copy: *c, Claim: s.Lease.Claim})
	if err != nil {
		return err
	}
	if res.State != nil {
		*s = *res.State
		p.noteLeaseState(*s)
	}
	return nil
}

// CanonicalHooks let the caller make each batch durable. Plan runs before the
// request is sent, with the full request including its record lines. Acked runs
// after the Hub confirmed it. A restart replays the Plan-ed request byte for
// byte, and only Acked may discard it.
type CanonicalHooks struct {
	// MaxRequestBytes caps the complete serialized request, not just its lines.
	// Zero preserves the legacy batching behavior. The cap affects only new
	// requests before Plan; callers must replay already persisted requests intact.
	MaxRequestBytes int64
	// TargetRequestBytes is a soft per-turn quantum for new batches. If one
	// indivisible record exceeds it, that record may still use MaxRequestBytes.
	// Persisted batches are replayed intact by the caller.
	TargetRequestBytes int64
	// MaxBatches limits how many NEW batches one call sends. Zero sends the whole
	// tail. A scheduler uses 1 so one lineage's long tail cannot spend a whole
	// budget window before other work gets its turn. The caller compares the
	// returned state's head with the local tail to see whether more remains.
	MaxBatches int
	Plan       func(lineage.Request) error
	Acked      func(lineage.Request) error
}

// CanonicalRequestLimitError means even a single complete canonical record and
// its request envelope exceed the configured wire capacity. Canonical records
// cannot be split or omitted to fit. No plan, charge or send occurs for it.
type CanonicalRequestLimitError struct {
	Size  int64
	Limit int64
}

func (e *CanonicalRequestLimitError) Error() string { return "canonical_request_too_large" }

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
	sent := 0
	for s.HistoryHead.Records < local.Records {
		if hooks != nil && hooks.MaxBatches > 0 && sent >= hooks.MaxBatches {
			return nil
		}
		start := s.HistoryHead.Records
		end := start
		size := 0
		for end < local.Records && end-start < 256 && (size+len(scan.Lines[end-base]) <= 512*1024 || (end == start && len(scan.Lines[end-base]) == 512*1024+1)) {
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
		var wire []byte
		if hooks != nil && hooks.MaxRequestBytes > 0 {
			limit := hooks.MaxRequestBytes
			if hooks.TargetRequestBytes > 0 {
				limit = min(limit, hooks.TargetRequestBytes)
			}
			candidate, raw, err := fitCanonicalRequest(q, scan, start, end, base, limit)
			var tooLarge *CanonicalRequestLimitError
			if errors.As(err, &tooLarge) && limit < hooks.MaxRequestBytes {
				// One complete record may borrow against later quanta. Do not
				// refill the rest of this batch up to the whole hourly capacity.
				q.ResultingHead = scan.Heads[start+1-base]
				q.Lines = scan.Lines[start-base : start+1-base]
				q.BatchID = digestID(q.Claim.LeaseID, q.ExpectedHead.Hash, q.ResultingHead.Hash)
				candidate, raw, err = fitCanonicalRequest(q, scan, start, start+1, base, hooks.MaxRequestBytes)
			}
			if err != nil {
				return err
			}
			q, wire = candidate, raw
		}
		// Charge the exact bytes the Hub receives: the JSON request body, not just the
		// record lines. JSON escaping and the envelope both count.
		if charge != nil {
			if wire == nil {
				var err error
				wire, err = json.Marshal(q)
				if err != nil {
					return err
				}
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
		res, err := p.Send(ctx, token, q)
		if err != nil {
			return err
		}
		if res.State == nil || res.State.ID != s.ID || res.State.HistoryHead != q.ResultingHead {
			// A malformed or unrelated ACK must not move the local head, clear
			// an outbox, or feed unchecked indexes into the next batch.
			return lineage.ErrConflict
		}
		*s = *res.State
		if hooks != nil && hooks.Acked != nil {
			if err := hooks.Acked(q); err != nil {
				return err
			}
		}
		sent++
	}
	return nil
}

// fitCanonicalRequest chooses the largest complete-line prefix of the bounded
// candidate whose entire JSON body fits. All candidates retain the same request
// identity; only the end head, complete lines and their derived batch ID change.
// This runs before persistence or outgoing work, never against a saved request.
func fitCanonicalRequest(q lineage.Request, scan lineage.Transcript, start, end, base, limit int64) (lineage.Request, []byte, error) {
	wire, err := json.Marshal(q)
	if err != nil || int64(len(wire)) <= limit {
		return q, wire, err
	}
	at := func(last int64) (lineage.Request, []byte, error) {
		candidate := q
		candidate.ResultingHead = scan.Heads[last-base]
		candidate.Lines = scan.Lines[start-base : last-base]
		candidate.BatchID = digestID(candidate.Claim.LeaseID, candidate.ExpectedHead.Hash, candidate.ResultingHead.Hash)
		raw, err := json.Marshal(candidate)
		return candidate, raw, err
	}
	best, bestWire, err := at(start + 1)
	if err != nil {
		return q, nil, err
	}
	if int64(len(bestWire)) > limit {
		return q, nil, &CanonicalRequestLimitError{Size: int64(len(bestWire)), Limit: limit}
	}
	// Adding a nonempty complete line grows the JSON array. Head hashes and batch
	// IDs have fixed widths, and the end counters cannot shrink. The raw candidate
	// is already bounded by 256 records / 512 KiB, so the search is bounded too.
	low, high := start+2, end-1
	for low <= high {
		mid := low + (high-low)/2
		candidate, raw, err := at(mid)
		if err != nil {
			return q, nil, err
		}
		if int64(len(raw)) <= limit {
			best, bestWire = candidate, raw
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best, bestWire, nil
}
