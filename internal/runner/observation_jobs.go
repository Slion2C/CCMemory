package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// Asynchronous native observation is opt-in through NativeReadAsync. With it set,
// Step never reads a native file. It queues one planning job per copy and
// operation, and it applies a finished job on a later tick only when the version
// still matches.
//
// A job reads and plans the window that observeWindow or CanResumeLocal would
// read. It never uploads, never acquires or renews a lease, and never writes
// ProtocolRunner state. Each proof is the strict NativeWindowStore read. File size
// and mtime decide only when a job is queued and when a finished job is stale.

const (
	observationWorkers  = 2
	observationLimit    = 32
	observationStopWait = 5 * time.Second
)

// ErrObservationPending means a resume check has no finished proof yet. The
// caller retries later. It is not a mismatch, so no restore may follow from it.
var ErrObservationPending = errors.New("native observation pending")

// ErrObservationWorkerPanic means a planning job panicked. The observation fails
// closed: nothing from that job reaches the Hub.
var ErrObservationWorkerPanic = errors.New("native observation worker panicked")

type observationOp string

const (
	observationOpObserve observationOp = "observe"
	observationOpResume  observationOp = "resume"
)

type observationKey struct {
	copyID string
	op     observationOp
}

// observationVersion lists every input that a planned read depends on. A finished
// job applies only to the same version.
type observationVersion struct {
	lineageID string
	copyID    string
	op        observationOp
	head      lineage.Head
	runtime   lineage.Runtime
	hasLease  bool
	claim     lineage.Claim
	path      string
	size      int64
	mtime     int64
}

func newObservationVersion(op observationOp, item sessions.Session, copyID string, runtime lineage.Runtime, s lineage.State) (observationVersion, error) {
	fi, err := os.Stat(item.File)
	if err != nil {
		return observationVersion{}, err
	}
	v := observationVersion{lineageID: s.ID, copyID: copyID, op: op, head: s.HistoryHead, runtime: runtime, path: item.File, size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	if s.Lease != nil {
		v.hasLease, v.claim = true, s.Lease.Claim
	}
	return v, nil
}

type observationResult struct {
	scan    lineage.Transcript
	more    bool
	diag    transcriptCache
	hasDiag bool
	err     error
}

// observationJob is one planned read. Its reader is a private ProtocolRunner
// clone, so a worker never reads a field that Step writes.
type observationJob struct {
	key     observationKey
	version observationVersion
	item    sessions.Session
	state   lineage.State // only ID and HistoryHead are set
	reader  *ProtocolRunner
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	result  observationResult
}

// observationQueue owns the workers of one ProtocolRunner. Its fields are guarded
// by mu, except planGate, which is written only before a job is admitted.
type observationQueue struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	jobs    map[observationKey]*observationJob
	pending chan *observationJob
	queued  int
	started bool
	wg      sync.WaitGroup
	stopped chan struct{}
	// planGate runs before each planning read. Tests use it to hold or fail a job.
	// Production leaves it nil.
	planGate func(ctx context.Context, copyID string) error
}

func newObservationQueue() *observationQueue {
	ctx, cancel := context.WithCancel(context.Background())
	return &observationQueue{ctx: ctx, cancel: cancel, jobs: map[observationKey]*observationJob{}, pending: make(chan *observationJob, observationLimit), stopped: make(chan struct{})}
}

// asyncObservations returns the queue of this Runner. It creates the queue on first
// use, and again after Bind or Close stopped the previous one. Only the Step, Bind
// or Close caller uses it.
func (p *ProtocolRunner) asyncObservations() *observationQueue {
	if p.observations == nil || p.observations.ctx.Err() != nil {
		p.observations = newObservationQueue()
	}
	return p.observations
}

// stopObservations cancels every queued or running observation of this Runner. It
// reports whether the workers exited within observationStopWait. Bind and Close call
// it before the state that jobs were planned for can change.
func (p *ProtocolRunner) stopObservations() bool {
	q := p.observations
	p.observations = nil
	if q == nil {
		return true
	}
	return q.stop()
}

// stop cancels all admitted jobs, then waits a bounded time for the workers.
func (q *observationQueue) stop() bool {
	q.mu.Lock()
	for key, job := range q.jobs {
		job.cancel()
		delete(q.jobs, key)
	}
	started := q.started
	q.mu.Unlock()
	q.cancel()
	if !started {
		return true
	}
	timer := time.NewTimer(observationStopWait)
	defer timer.Stop()
	select {
	case <-q.stopped:
		return true
	case <-timer.C:
		return false
	}
}

// admit queues job when the limits allow it. False means nothing was queued, and the
// caller reports the read as pending.
func (q *observationQueue) admit(job *observationJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil || q.queued >= observationLimit {
		return false
	}
	if _, busy := q.jobs[job.key]; busy {
		return false
	}
	if len(q.jobs) >= observationLimit && !q.evictFinishedLocked() {
		return false
	}
	job.ctx, job.cancel = context.WithCancel(q.ctx)
	if !q.started {
		q.startLocked()
	}
	select {
	case q.pending <- job:
	default:
		job.cancel()
		return false
	}
	q.queued++
	q.jobs[job.key] = job
	return true
}

// evictFinishedLocked drops one finished job whose result nobody has taken. It
// returns false when every admitted job is still in flight.
func (q *observationQueue) evictFinishedLocked() bool {
	for key, job := range q.jobs {
		select {
		case <-job.done:
			job.cancel()
			delete(q.jobs, key)
			return true
		default:
		}
	}
	return false
}

func (q *observationQueue) startLocked() {
	q.started = true
	q.wg.Add(observationWorkers)
	for i := 0; i < observationWorkers; i++ {
		go q.worker()
	}
	go func() {
		q.wg.Wait()
		close(q.stopped)
	}()
}

func (q *observationQueue) worker() {
	defer q.wg.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case job := <-q.pending:
			q.mu.Lock()
			q.queued--
			q.mu.Unlock()
			q.run(job)
		}
	}
}

func (q *observationQueue) run(job *observationJob) {
	defer close(job.done)
	defer job.cancel()
	if err := job.ctx.Err(); err != nil {
		job.result = observationResult{err: err}
		return
	}
	job.result = q.plan(job)
}

// plan runs one planning read. A panic becomes a typed error, and its value is not
// kept, because it can contain native text.
func (q *observationQueue) plan(job *observationJob) (res observationResult) {
	defer func() {
		if recover() != nil {
			res = observationResult{err: &observationPanicError{op: job.key.op}}
		}
	}()
	if gate := q.planGate; gate != nil {
		if err := gate(job.ctx, job.key.copyID); err != nil {
			return observationResult{err: err}
		}
	}
	return planObservation(job.ctx, job)
}

// planObservation reads only through job.reader. It runs on a worker goroutine.
func planObservation(ctx context.Context, job *observationJob) observationResult {
	var res observationResult
	var err error
	copyID := job.key.copyID
	if job.key.op == observationOpResume {
		var win livesync.NativeWindow
		win, err = job.reader.readObservedWindow(ctx, job.item, copyID, job.state.HistoryHead)
		res.scan, res.more = win.Transcript, win.More
	} else {
		res.scan, err = job.reader.observeWindow(ctx, job.item, copyID, job.state)
	}
	if err != nil {
		return observationResult{err: err}
	}
	res.diag, res.hasDiag = job.reader.transcriptCache[copyID]
	return res
}

// take returns the finished result for key when the job's version equals v, and it
// removes the job. A job for another version is cancelled and removed, so its result
// is never returned. pending reports a job for v that has not finished yet.
func (q *observationQueue) take(key observationKey, v observationVersion) (res observationResult, finished, pending bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	job := q.jobs[key]
	if job == nil {
		return observationResult{}, false, false
	}
	if job.version != v {
		job.cancel()
		delete(q.jobs, key)
		return observationResult{}, false, false
	}
	select {
	case <-job.done:
		delete(q.jobs, key)
		job.cancel()
		return job.result, true, false
	default:
		return observationResult{}, false, true
	}
}

type observationPanicError struct{ op observationOp }

func (e *observationPanicError) Error() string {
	return fmt.Sprintf("native %s observation failed closed after a worker panic", e.op)
}

func (e *observationPanicError) Unwrap() error { return ErrObservationWorkerPanic }

// newObservationJob builds the job for one read. It copies the values that planning
// needs: the directory, the transport, the token and the adapter map. The worker
// gets its own diagnostic map, and it never sees the Step state.
func (p *ProtocolRunner) newObservationJob(key observationKey, v observationVersion, item sessions.Session, s lineage.State) *observationJob {
	adapters := make(map[string]sessions.TranscriptAdapter, len(p.Adapters))
	for name, adapter := range p.Adapters {
		adapters[name] = adapter
	}
	return &observationJob{
		key: key, version: v, item: item,
		state:  lineage.State{ID: s.ID, HistoryHead: s.HistoryHead},
		reader: &ProtocolRunner{Dir: p.Dir, Transport: p.Transport, Adapters: adapters, token: p.token, transcriptCache: map[string]transcriptCache{}},
		done:   make(chan struct{}),
	}
}

// asyncResult returns the finished read of op for copy copyID when its version
// matches the current state, and it consumes that result. Otherwise it queues one
// read for the current version, unless one is already in flight. ready is false while
// the read is pending or was refused by the limits.
func (p *ProtocolRunner) asyncResult(item sessions.Session, op observationOp, copyID string, s lineage.State) (res observationResult, ready bool, err error) {
	v, err := newObservationVersion(op, item, copyID, p.runtime, s)
	if err != nil {
		return observationResult{}, false, err
	}
	q := p.asyncObservations()
	key := observationKey{copyID: copyID, op: op}
	res, finished, pending := q.take(key, v)
	if finished {
		if res.err == nil && res.hasDiag {
			if p.transcriptCache == nil {
				p.transcriptCache = map[string]transcriptCache{}
			}
			p.transcriptCache[copyID] = res.diag
		}
		return res, true, nil
	}
	if !pending {
		q.admit(p.newObservationJob(key, v, item, s))
	}
	return observationResult{}, false, nil
}

// advanceAsync applies a finished observation of s. While the read is pending, an
// owned lease is kept alive with metadata only. No lease is acquired before a proof
// is ready.
func (p *ProtocolRunner) advanceAsync(ctx context.Context, item sessions.Session, s *lineage.State, c *lineage.Copy) error {
	if p.observationYielded(*s) {
		return nil
	}
	res, ready, err := p.asyncResult(item, observationOpObserve, c.ID, *s)
	if err != nil {
		return err
	}
	if !ready {
		if s.Lease == nil || s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID {
			return nil
		}
		return p.deferredMetadata(ctx, s, c)
	}
	if res.err != nil {
		return res.err
	}
	if err := p.uploadFromCommon(ctx, s, c, res.scan, res.scan.Base, p.DeferBodies); err != nil {
		if errors.Is(err, errObservationDeferred) {
			return nil
		}
		return err
	}
	return nil
}
