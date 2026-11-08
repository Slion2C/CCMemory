package runner

import "context"

// SetObservationGateForTest installs a gate that runs before each planning read of
// p. The gate can hold or fail a read. Production never sets it.
func SetObservationGateForTest(p *ProtocolRunner, gate func(ctx context.Context, copyID string) error) {
	p.asyncObservations().planGate = gate
}

// AdmitObservationForTest queues an observe job for copyID without a copy record. It
// reports whether the queue admitted the job.
func AdmitObservationForTest(p *ProtocolRunner, copyID string) bool {
	return p.asyncObservations().admit(&observationJob{key: observationKey{copyID: copyID, op: observationOpObserve}, done: make(chan struct{})})
}

// ObservationJobsForTest returns the number of admitted jobs of p, finished or not.
func ObservationJobsForTest(p *ProtocolRunner) int {
	q := p.observations
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.jobs)
}

// ObservationInFlightForTest returns the admitted jobs of p that have not finished.
func ObservationInFlightForTest(p *ProtocolRunner) int {
	q := p.observations
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, job := range q.jobs {
		select {
		case <-job.done:
		default:
			n++
		}
	}
	return n
}

// ObservationStoppedForTest returns a channel that closes when the workers of the
// current queue of p exit. It is nil when p has no queue.
func ObservationStoppedForTest(p *ProtocolRunner) <-chan struct{} {
	if p.observations == nil {
		return nil
	}
	return p.observations.stopped
}

// SetProcessEntryForTest records a process entry. A nil process models an entry whose
// owner is unknown.
func SetProcessEntryForTest(p *ProtocolRunner, id string, process ManagedProcess) {
	p.processes[id] = process
}

// SetHomeLockForTest records the release callback of a home lock.
func SetHomeLockForTest(p *ProtocolRunner, home string, release func()) {
	p.homeLocks[home] = release
}

// ProcessEntryCountForTest returns the number of process entries of p, including nil ones.
func ProcessEntryCountForTest(p *ProtocolRunner) int { return len(p.processes) }

// HomeLockCountForTest returns the number of home locks held by p.
func HomeLockCountForTest(p *ProtocolRunner) int { return len(p.homeLocks) }

// BindIdentityForTest returns the device and runtime ID that Bind last accepted.
func BindIdentityForTest(p *ProtocolRunner) (device, runtimeID string) {
	return p.device, p.runtimeID
}
