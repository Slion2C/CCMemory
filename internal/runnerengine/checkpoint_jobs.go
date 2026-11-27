package runnerengine

import (
	"context"
	"sync"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// runStateStopped is the lineage.Run state of a finished execution. lineage keeps
// run states as wire strings; DecideStop is the writer.
const runStateStopped = "stopped"

// One Git/CAS transfer and one maintenance pass may run while the control
// connection continues heartbeats, stop processing, and observation.
//
// Periodic and manual checkpoint captures stay asynchronous: the caller must not
// wait on a large upload. A terminal report (stop evidence, a stopped run, or a
// closing Runner/handoff) is different: its final checkpoint must land before
// stop.evidence names it, so that publication is synchronous. A pending upload for
// the same checkpoint is reused rather than restarted, and a terminal publication
// never returns ErrCheckpointUploading.
func ConfigureCheckpointJobs(parent context.Context, p *runner.ProtocolRunner) (func(func(context.Context)), func()) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	maintenance := make(chan struct{}, 1)

	type publication struct {
		code           *lineage.CodeBinding
		recoverability string
		err            error
	}
	type upload struct {
		id   string
		done chan struct{}
		pub  publication
	}
	var mu sync.Mutex
	stopped := false
	var active *upload
	finished := map[string]publication{}

	// reapLocked turns a completed background upload into a reusable result.
	reapLocked := func() {
		if active == nil {
			return
		}
		select {
		case <-active.done:
			finished[active.id] = active.pub
			active = nil
		default:
		}
	}
	// applyCompleted hands a reused result back through the caller's receipt.
	applyCompleted := func(r *runner.ProtocolReceipt, completed publication) error {
		if r.Checkpoint != nil {
			r.Checkpoint.Code, r.Checkpoint.Recoverability = completed.code, completed.recoverability
		}
		return completed.err
	}
	// terminal reports whether this publication must finish before a shutdown or a
	// handoff stop may proceed. A closed job set also counts: no background request
	// may start after the maintenance workers converged. Evidence alone is not a
	// terminal signal: a stop report may be sent while the final checkpoint is
	// still blocked on the network, and waiting there would delay the stop proof
	// without making the checkpoint cover the tail.
	terminal := func(r runner.ProtocolReceipt) bool {
		mu.Lock()
		closed := stopped
		mu.Unlock()
		return closed || r.Run.State == runStateStopped || p.BlockingPublish()
	}

	schedule := func(work func(context.Context)) {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		select {
		case maintenance <- struct{}{}:
		default:
			mu.Unlock()
			return
		}
		wg.Add(1)
		mu.Unlock()
		go func() {
			defer wg.Done()
			defer func() { <-maintenance }()
			work(ctx)
		}()
	}

	transfer := p.Publish
	if transfer == nil {
		transfer = func(context.Context, string, runner.ProtocolReceipt) error { return nil }
	}
	// publishTerminal runs the transfer under the caller's context. It must not
	// return ErrCheckpointUploading: the stop evidence depends on this result.
	publishTerminal := func(call context.Context, token string, r runner.ProtocolReceipt) error {
		mu.Lock()
		reapLocked()
		completed, reused := finished[r.Checkpoint.ID]
		if reused {
			delete(finished, r.Checkpoint.ID)
		}
		var wait *upload
		if !reused && active != nil && active.id == r.Checkpoint.ID {
			// This call owns the finished background upload's result.
			wait = active
			active = nil
		}
		mu.Unlock()
		if reused {
			return applyCompleted(&r, completed)
		}
		if wait != nil {
			select {
			case <-call.Done():
				// Keep the result for a later terminal replay instead of losing it.
				mu.Lock()
				if active == nil {
					active = wait
				}
				mu.Unlock()
				return call.Err()
			case <-wait.done:
			}
			mu.Lock()
			completed = wait.pub
			mu.Unlock()
			return applyCompleted(&r, completed)
		}
		err := transfer(call, token, r)
		completed = publication{err: err}
		if r.Checkpoint != nil {
			completed.code, completed.recoverability = r.Checkpoint.Code, r.Checkpoint.Recoverability
		}
		return applyCompleted(&r, completed)
	}
	// publishBackground queues one periodic/manual upload. Only one may run at a
	// time; a later capture reuses a completed result instead of re-uploading.
	publishBackground := func(call context.Context, token string, r runner.ProtocolReceipt) error {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return publishTerminal(call, token, r)
		}
		reapLocked()
		if completed, ok := finished[r.Checkpoint.ID]; ok {
			delete(finished, r.Checkpoint.ID)
			mu.Unlock()
			return applyCompleted(&r, completed)
		}
		if active != nil {
			mu.Unlock()
			return runner.ErrCheckpointUploading
		}
		cp := *r.Checkpoint
		r.Checkpoint = &cp
		uploading := &upload{id: r.Checkpoint.ID, done: make(chan struct{})}
		active = uploading
		wg.Add(1)
		mu.Unlock()
		go func() {
			defer wg.Done()
			err := transfer(ctx, token, r)
			mu.Lock()
			uploading.pub = publication{code: cp.Code, recoverability: cp.Recoverability, err: err}
			close(uploading.done)
			mu.Unlock()
		}()
		return runner.ErrCheckpointUploading
	}
	p.Publish = func(call context.Context, token string, r runner.ProtocolReceipt) error {
		if r.Checkpoint == nil || r.Checkpoint.Workspace == nil {
			return transfer(call, token, r)
		}
		if terminal(r) {
			return publishTerminal(call, token, r)
		}
		return publishBackground(call, token, r)
	}
	// stopMaintenanceAndUploads converges both background workers before
	// runtime.release: no maintenance pass and no checkpoint transfer may start or
	// outlive this call. Canceling is safe because a terminal stop uploads its own
	// final checkpoint synchronously in Close/StopForHandoff.
	stopMaintenanceAndUploads := func() {
		mu.Lock()
		already := stopped
		stopped = true
		mu.Unlock()
		if already {
			return
		}
		cancel()
		wg.Wait()
	}
	return schedule, stopMaintenanceAndUploads
}
