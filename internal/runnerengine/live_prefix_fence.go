package runnerengine

import (
	"agentrepo/internal/live"
	"agentrepo/internal/sessions/lineage"
)

// Legacy exact-head outboxes impose a local dependency barrier, not a new
// fairness guarantee for old Hubs. Never rewrite them to opt in retroactively.
// A projection outbox only matters while that channel is enabled: with the
// channel off it can never drain, so it must not block canonical history.
func (l *LiveSync) legacyLiveOutbox(source string) bool {
	if l.projectionEnabled {
		if q, ok, err := (livesync.ProjectionStore{Dir: l.dir}).LoadPublish(source); err == nil && ok && q.Live != nil && q.Live.FenceMode == "" {
			return true
		}
	}
	_, legacy, err := l.deltaFacts(source)
	if err != nil {
		return false
	}
	return legacy
}

func (l *LiveSync) learnLiveCapabilities(snap lineage.Snapshot) {
	l.offer.Learn(snap)
}

// Only new requests opt in. Persisted outboxes are never re-stamped. Their
// exact-head semantics stay intact when replayed to either old or new Hubs.
func (l *LiveSync) liveRequest(s lineage.State, c lineage.Copy, kind, batchID string, manifest []byte, rebase bool, baseline string) lineage.Request {
	q := liveRequest(s, c, kind, batchID, manifest, rebase, baseline)
	enabled := l.offer.PrefixFence()
	if enabled {
		q.Live.FenceMode = lineage.LiveFenceModePrefix
	}
	return q
}
