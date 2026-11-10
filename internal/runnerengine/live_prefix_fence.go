package runnerengine

import (
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
	"path/filepath"
)

// Legacy exact-head outboxes impose a local dependency barrier, not a new
// fairness guarantee for old Hubs. Never rewrite them to opt in retroactively.
func (l *LiveSync) legacyLiveOutbox(source string) bool {
	if q, ok, err := (livesync.ProjectionStore{Dir: l.dir}).LoadPublish(source); err == nil && ok && q.Live != nil && q.Live.FenceMode == "" {
		return true
	}
	tasks, err := (livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}).Load()
	if err != nil {
		return false
	}
	for _, task := range tasks {
		if task.SourceKey == source && task.Publish != nil && task.Publish.Live != nil && task.Publish.Live.FenceMode == "" {
			return true
		}
	}
	return false
}

func supportsLivePrefixFence(snap lineage.Snapshot) bool {
	for _, capability := range snap.Capabilities {
		if capability == lineage.CapabilityLivePrefixFence {
			return true
		}
	}
	return false
}

func supportsLiveQuotaStatus(snap lineage.Snapshot) bool {
	for _, capability := range snap.Capabilities {
		if capability == lineage.CapabilityLiveQuotaStatus {
			return true
		}
	}
	return false
}

func (l *LiveSync) learnLiveCapabilities(snap lineage.Snapshot) {
	l.mu.Lock()
	l.livePrefixFence = supportsLivePrefixFence(snap)
	l.liveQuotaStatus = supportsLiveQuotaStatus(snap)
	l.mu.Unlock()
}

// Only new requests opt in. Persisted outboxes are never re-stamped. Their
// exact-head semantics stay intact when replayed to either old or new Hubs.
func (l *LiveSync) liveRequest(s lineage.State, c lineage.Copy, kind, batchID string, manifest []byte, rebase bool, baseline string) lineage.Request {
	q := liveRequest(s, c, kind, batchID, manifest, rebase, baseline)
	l.mu.Lock()
	enabled := l.livePrefixFence
	l.mu.Unlock()
	if enabled {
		q.Live.FenceMode = lineage.LiveFenceModePrefix
	}
	return q
}
