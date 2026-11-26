package runnerengine

import (
	"context"
	"errors"
	"sync"
	"time"
)

const livePreparationWorkers = 2
const livePreparationLimit = 32
const livePreparationIdleTTL = time.Minute

// A preparation may do cancellable CPU/private-file work, but MUST NOT send
// uploads, mutate shared channel tracks or advance a protocol/ledger cursor.
// Only the network worker consumes the immutable result and rechecks authority.
type livePreparation struct {
	version   string
	requested time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	fn        func(context.Context) (any, error)
	done      chan struct{}
	value     any
	err       error
}

type livePreparations struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	jobs    map[string]*livePreparation
	queue   chan *livePreparation
	stopped chan struct{}
	// onDone is called after a job finishes successfully. The worker uses it to
	// wake the network owner so the prepared value is consumed on the next pass
	// instead of waiting for the next ticker. Failed jobs never wake, otherwise a
	// persistently failing source would spin a hot loop.
	onDone func()
}

func newLivePreparations(owner context.Context, onDone func()) *livePreparations {
	ctx, cancel := context.WithCancel(owner)
	p := &livePreparations{ctx: ctx, cancel: cancel, jobs: map[string]*livePreparation{}, queue: make(chan *livePreparation, livePreparationLimit), stopped: make(chan struct{}), onDone: onDone}
	var workers sync.WaitGroup
	workers.Add(livePreparationWorkers)
	for i := 0; i < livePreparationWorkers; i++ {
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-p.queue:
					if err := job.ctx.Err(); err != nil {
						job.err = err
					} else {
						job.value, job.err = runLivePreparation(job.ctx, job.fn)
					}
					close(job.done)
					if job.err == nil && p.onDone != nil {
						p.onDone()
					}
				}
			}
		}()
	}
	go func() { workers.Wait(); close(p.stopped) }()
	return p
}

var errLivePreparationPanic = errors.New("live preparation failed internally")

func runLivePreparation(ctx context.Context, fn func(context.Context) (any, error)) (value any, err error) {
	defer func() {
		if recover() != nil {
			value = nil
			err = errLivePreparationPanic
		}
	}()
	return fn(ctx)
}

func (p *livePreparations) get(ctx context.Context, key, version string, fn func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if key == "" || version == "" || fn == nil {
		return nil, errors.New("invalid live preparation identity")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	if old := p.jobs[key]; old != nil {
		old.requested = now
		if old.version == version {
			select {
			case <-old.done:
				delete(p.jobs, key)
				old.cancel()
				return old.value, old.err
			default:
				return nil, errUnitYield
			}
		}
		old.cancel()
		delete(p.jobs, key)
	}
	p.pruneLocked(now)
	if len(p.jobs) >= livePreparationLimit {
		return nil, errUnitYield
	}
	jobCtx, cancel := context.WithCancel(p.ctx)
	job := &livePreparation{version: version, requested: now, ctx: jobCtx, cancel: cancel, fn: fn, done: make(chan struct{})}
	select {
	case p.queue <- job:
		p.jobs[key] = job
		return nil, errUnitYield
	default:
		cancel()
		return nil, errUnitYield
	}
}

// Lost leases/sources must not strand all admission slots. Results are only
// preparation caches, so evicting an unused completed result is safe: a later
// consumer recomputes it and no protocol cursor was committed by this queue.
func (p *livePreparations) pruneLocked(now time.Time) {
	for key, job := range p.jobs {
		if now.Sub(job.requested) >= livePreparationIdleTTL {
			job.cancel()
			delete(p.jobs, key)
		}
	}
	if len(p.jobs) < livePreparationLimit {
		return
	}
	oldestKey := ""
	var oldest time.Time
	for key, job := range p.jobs {
		select {
		case <-job.done:
			if oldestKey == "" || job.requested.Before(oldest) || (job.requested.Equal(oldest) && key < oldestKey) {
				oldestKey = key
				oldest = job.requested
			}
		default:
		}
	}
	if oldestKey != "" {
		p.jobs[oldestKey].cancel()
		delete(p.jobs, oldestKey)
	}
}

// wait waits only for jobs already admitted. It is useful for deterministic
// tests and shutdown; normal ticks never wait on preparation completion.
func (p *livePreparations) wait(ctx context.Context) error {
	p.mu.Lock()
	jobs := make([]*livePreparation, 0, len(p.jobs))
	for _, j := range p.jobs {
		jobs = append(jobs, j)
	}
	p.mu.Unlock()
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.ctx.Done():
			return p.ctx.Err()
		case <-job.done:
		}
	}
	return nil
}

func (p *livePreparations) close(ctx context.Context) error {
	p.cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.stopped:
		return nil
	}
}

// signalPrepReady wakes the worker after a successful preparation. It never
// blocks: the channel has capacity one and a pending wake already covers this
// completion. A worker without the channel (tests constructing LiveSync
// directly) simply ignores it.
func (l *LiveSync) signalPrepReady() {
	if l.prepReady == nil {
		return
	}
	select {
	case l.prepReady <- struct{}{}:
	default:
	}
}

func (l *LiveSync) prepare(ctx context.Context, key, version string, fn func(context.Context) (any, error)) (any, error) {
	if !l.sched.active {
		return fn(ctx)
	}
	l.prepareMu.Lock()
	if l.preparations == nil || l.preparations.ctx.Err() != nil {
		l.preparations = newLivePreparations(ctx, l.signalPrepReady)
	}
	p := l.preparations
	l.prepareMu.Unlock()
	return p.get(ctx, key, version, fn)
}

func (l *LiveSync) waitPreparations(ctx context.Context) error {
	l.prepareMu.Lock()
	p := l.preparations
	l.prepareMu.Unlock()
	if p == nil {
		return nil
	}
	return p.wait(ctx)
}

func (l *LiveSync) preparationShutdownError() error {
	l.prepareMu.Lock()
	defer l.prepareMu.Unlock()
	return l.preparationCloseError
}

func (l *LiveSync) closePreparations(ctx context.Context) error {
	l.prepareMu.Lock()
	p := l.preparations
	l.prepareMu.Unlock()
	if p == nil {
		return nil
	}
	return p.close(ctx)
}

// ClosePreparations stops the worker's bounded preparation goroutines and
// returns the final preparation error. Tests call it when they drive the worker
// directly instead of through Run.
func (l *LiveSync) ClosePreparations(ctx context.Context) error { return l.closePreparations(ctx) }
