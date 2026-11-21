package runner

import (
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Lease and reservation renewals are the only protocol writes an idle Runner
// repeats forever. Step runs every few seconds, but the Hub lease lasts a full
// minute, so renewing on every pass is pure control-plane overhead. This file
// throttles those renewals without weakening the fence: an expiry margin forces
// a renewal whenever the stored authority is about to lapse.

// DefaultHeartbeatInterval is the production renewal period. It stays well below
// the Hub's lease duration, so a missed or delayed tick cannot let a live lease
// expire.
const DefaultHeartbeatInterval = 20 * time.Second

// renewExpiryMargin renews early when the Hub-stored expiry is this close,
// independent of the local schedule. It absorbs clock skew and a long Step pass.
const renewExpiryMargin = 5 * time.Second

func leaseRenewalKey(l lineage.Lease) string { return "lease:" + l.Claim.LeaseID }
func initRenewalKey(runID string) string     { return "init:" + runID }

// now is the Runner's time source for renewal scheduling.
func (p *ProtocolRunner) now() time.Time {
	if p.Clock != nil {
		return p.Clock()
	}
	return time.Now()
}

// renewalDue reports whether key's authority must be renewed on this pass. A
// non-positive interval renews on every pass, which is the historical behavior.
func (p *ProtocolRunner) renewalDue(key string) bool {
	if p.HeartbeatInterval <= 0 {
		return true
	}
	last, ok := p.lastHeartbeat[key]
	if !ok {
		return true
	}
	return !p.now().Before(last.Add(p.HeartbeatInterval))
}

// leaseRenewalDue is renewalDue plus the expiry margin. It is used for owned
// leases, whose stored expiry the Runner can read from the snapshot.
func (p *ProtocolRunner) leaseRenewalDue(l lineage.Lease) bool {
	if p.HeartbeatInterval <= 0 {
		return true
	}
	if !l.ExpiresAt.IsZero() && l.ExpiresAt.Sub(p.now()) <= p.HeartbeatInterval+renewExpiryMargin {
		return true
	}
	return p.renewalDue(leaseRenewalKey(l))
}

// noteRenewed records that key's authority expiry was just refreshed. It is
// called only from the Step path, which runMu serializes.
func (p *ProtocolRunner) noteRenewed(key string) {
	if p.HeartbeatInterval <= 0 {
		return
	}
	if p.lastHeartbeat == nil {
		p.lastHeartbeat = map[string]time.Time{}
	}
	p.lastHeartbeat[key] = p.now()
}

// noteLeaseState marks a lease that a successful action just created or renewed.
// Acquiring a lease starts its renewal clock.
func (p *ProtocolRunner) noteLeaseState(s lineage.State) {
	if s.Lease == nil {
		return
	}
	p.noteRenewed(leaseRenewalKey(*s.Lease))
}

// forgetStaleRenewals drops bookkeeping for leases and initializing runs that the
// latest snapshot no longer contains, so the map cannot grow across sessions.
func (p *ProtocolRunner) forgetStaleRenewals(snap lineage.Snapshot) {
	if len(p.lastHeartbeat) == 0 {
		return
	}
	leases := map[string]bool{}
	runs := map[string]bool{}
	for _, s := range snap.States {
		if s.Lease != nil {
			leases[leaseRenewalKey(*s.Lease)] = true
		}
		for id, run := range s.Runs {
			if run.State == "initializing" || run.State == "starting" {
				runs[initRenewalKey(id)] = true
			}
		}
	}
	for key := range p.lastHeartbeat {
		if !leases[key] && !runs[key] {
			delete(p.lastHeartbeat, key)
		}
	}
}
