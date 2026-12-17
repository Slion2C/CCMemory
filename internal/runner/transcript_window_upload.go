package runner

import (
	"context"
	"errors"
	"fmt"

	"agentrepo/internal/sessions/lineage"
)

// errObservationDeferred means the Hub refused observation authority for this
// pass: another runtime owns the session, its maintainer is elsewhere, or a
// start reservation is still open. Background observation just retries later;
// an explicit sync must report it instead of completing with zero records.
var errObservationDeferred = errors.New("会话正在启动或被占用，暂时无法读取原生历史")

// observationYielded reports whether this Runner must leave the copy's history
// alone. That happens when the application paused observation, or when an
// explicit Hub start on another runtime takes over update responsibility.
func (p *ProtocolRunner) observationYielded(s lineage.State) bool {
	if p.ObservationPaused[s.ID] && (s.Lease == nil || s.Lease.Mode == "observed") {
		return true
	}
	next := s.Runs[s.CurrentRun]
	return next.Origin == "hub" && next.Runtime != p.runtime && (next.State == "pending" || next.State == "starting" || next.State == "initializing")
}

// headIndex returns the position of head in scan.Heads. ok is false when scan
// does not contain head at its record count.
func headIndex(scan lineage.Transcript, head lineage.Head) (int64, bool) {
	i := head.Records - scan.Base.Records
	if i < 0 || i >= int64(len(scan.Heads)) || scan.Heads[i] != head {
		return 0, false
	}
	return i, true
}

// commonWithScan returns the common head of a full transcript (Base zero). It is
// the legacy comparison used by the stop and capture paths. It walks Hub pages
// from the empty head while each page line reproduces the scan.
func (p *ProtocolRunner) commonWithScan(ctx context.Context, s lineage.State, scan lineage.Transcript) (lineage.Head, error) {
	if len(scan.Heads) == 0 {
		return lineage.Head{}, lineage.ErrConflict
	}
	if _, ok := headIndex(scan, s.HistoryHead); ok {
		return s.HistoryHead, nil
	}
	local := scan.Heads[len(scan.Heads)-1]
	base := lineage.EmptyHead()
	for base.Records < s.HistoryHead.Records && base.Records < local.Records {
		page, err := p.Transport.ProtocolHistory(ctx, p.token, s.ID, base.Records)
		if err != nil {
			return lineage.Head{}, err
		}
		if page.From != base || len(page.Lines) == 0 {
			return lineage.Head{}, lineage.ErrConflict
		}
		diverged := false
		for _, line := range page.Lines {
			next, err := lineage.Advance(base, []string{line})
			if err != nil {
				return lineage.Head{}, err
			}
			if _, ok := headIndex(scan, next); !ok {
				diverged = true
				break
			}
			base = next
		}
		if diverged {
			break
		}
	}
	return base, nil
}

// uploadFromCommon publishes the records of scan that follow base. base must be a
// head that scan contains. scan is either a full transcript or one bounded window.
// Every index into scan is relative to scan.Base, so a window needs no record
// before its own start. The local head is the end of scan, so one window is the
// most that a single call publishes.
func (p *ProtocolRunner) uploadFromCommon(ctx context.Context, s *lineage.State, c *lineage.Copy, scan lineage.Transcript, base lineage.Head, deferBodies bool) error {
	if p.observationYielded(*s) {
		return nil
	}
	if _, ok := headIndex(scan, base); !ok {
		return lineage.ErrConflict
	}
	local := scan.Heads[len(scan.Heads)-1]
	if run := s.Runs[s.CurrentRun]; run.State == "pending" && run.Runtime == p.runtime && run.CopyID == c.ID && base != s.HistoryHead {
		return lineage.ErrCheckpointLag
	}
	if local == base && s.Lease == nil {
		selected := p.Selection != nil && (p.Selection[c.ID] == s.ID || p.Selection[PhysicalCopyID(p.device, c.HomeID, c.FileInstanceID, c.NativeKey)] == s.ID)
		if selected && local == s.HistoryHead {
			res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: base, LocalHead: local, WantLease: true})
			if err != nil {
				return err
			}
			*s = *res.State
			p.noteLeaseState(*s)
			return nil
		}
		// A Hub start intent chooses its Copy only after checking local files.
		// When this copy is already at the Hub head, explicitly acquire an
		// observed lease before reserving its same-copy managed upgrade.
		for _, run := range s.Runs {
			pendingLocal := run.State == "pending" && run.ID == s.CurrentRun && run.Runtime == p.runtime && local == s.HistoryHead
			sameCopy := run.CopyID == c.ID || (run.CopyID == "" && run.Origin == "hub" && pendingLocal)
			if sameCopy && run.Runtime.DeviceID == p.device && (run.State == "not_started" || run.State == "failed" || pendingLocal) {
				res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: base, LocalHead: local, WantLease: true})
				if err != nil {
					return err
				}
				*s = *res.State
				p.noteLeaseState(*s)
				break
			}
		}
		return nil
	}
	if base != s.HistoryHead || (s.Lease != nil && (s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID)) || (s.Lease == nil && !s.CanObserve(p.device)) {
		if local == base {
			return nil
		}
		// A live lease on this physical copy cannot be forked underneath its
		// process. Stop/reconcile first; external writers stay untouched.
		res, err := p.action(ctx, lineage.Request{Action: "fork.create", LineageID: s.ID, Copy: *c, Base: base, ForkID: "fork-" + protocolID(), ForkCopyID: protocolID()})
		if err != nil {
			return err
		}
		*s, *c = *res.State, *res.Copy
	}
	// With DeferBodies, record bodies never travel on this path. The lease is
	// kept current with metadata only, and the tail waits for FlushCanonical.
	// Managed leases defer too. Their tail goes out through the same budgeted
	// FlushCanonical schedule, which binds to the lease and runtime, so a managed
	// run never sends tool bodies on the Step path.
	if deferBodies {
		return p.deferredMetadata(ctx, s, c)
	}
	for s.HistoryHead.Records < local.Records || (s.Lease != nil && s.Lease.Runtime == p.runtime && s.Lease.CopyID == c.ID) {
		// Validate the head before it becomes an index. An ACK that names a
		// position outside this scan is a conflict, not a slice bound.
		from := s.HistoryHead
		rs, ok := headIndex(scan, from)
		if !ok {
			return lineage.ErrConflict
		}
		re := rs
		size := 0
		for re < int64(len(scan.Lines)) && re-rs < 256 && size+len(scan.Lines[re]) <= 512*1024 {
			size += len(scan.Lines[re])
			re++
		}
		if re == rs && rs < int64(len(scan.Lines)) {
			return fmt.Errorf("protocol record exceeds batch limit")
		}
		end := scan.Heads[re]
		if s.Lease == nil {
			res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: from, LocalHead: end, Lines: scan.Lines[rs:re], WantLease: re > rs})
			if err != nil {
				return err
			}
			*s = *res.State
			p.noteLeaseState(*s)
			if res.Authority != "claim" {
				// Nothing was uploaded: the Hub did not grant this Runner
				// authority. An explicit sync turns this into a visible failure
				// instead of a silent "completed with 0 records".
				return errObservationDeferred
			}
			if s.HistoryHead != from {
				return lineage.ErrConflict
			}
		}
		if s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID {
			return lineage.ErrFenced
		}
		// With nothing new to send this pass exists only to keep the lease alive,
		// and renewals are throttled to a fraction of the Hub lease duration.
		if re == rs && !p.leaseRenewalDue(*s.Lease) {
			return nil
		}
		q := lineage.Request{Action: "observer.heartbeat", LineageID: s.ID, Copy: *c, Claim: s.Lease.Claim}
		if re > rs {
			q.Action = "history.batch"
			q.ExpectedHead = from
			q.ResultingHead = end
			q.Lines = scan.Lines[rs:re]
			q.BatchID = digestID(q.Claim.LeaseID, q.ExpectedHead.Hash, q.ResultingHead.Hash)
		}
		res, err := p.action(ctx, q)
		if err != nil {
			return err
		}
		*s = *res.State
		if q.Action == "observer.heartbeat" {
			p.noteLeaseState(*s)
		}
		if s.HistoryHead == local {
			return nil
		}
	}
	return nil
}
