package runnerengine

import (
	"context"
	"sync"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// One Git/CAS transfer and one maintenance pass may run while the control
// connection continues heartbeats, stop processing, and observation.
func ConfigureCheckpointJobs(parent context.Context, p *runner.ProtocolRunner) (func(func(context.Context)), func()) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	maintenance := make(chan struct{}, 1)
	schedule := func(work func(context.Context)) {
		select {
		case maintenance <- struct{}{}:
		default:
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-maintenance }()
			work(ctx)
		}()
	}
	transfer := p.Publish
	type publication struct {
		code           *lineage.CodeBinding
		recoverability string
		err            error
	}
	var mu sync.Mutex
	finished := map[string]publication{}
	var active string
	var result chan publication
	p.Publish = func(call context.Context, token string, r runner.ProtocolReceipt) error {
		if r.Checkpoint.Workspace == nil {
			return transfer(call, token, r)
		}
		mu.Lock()
		defer mu.Unlock()
		if active != "" {
			select {
			case completed := <-result:
				finished[active] = completed
				active = ""
			default:
			}
		}
		if completed, ok := finished[r.Checkpoint.ID]; ok {
			delete(finished, r.Checkpoint.ID)
			r.Checkpoint.Code, r.Checkpoint.Recoverability = completed.code, completed.recoverability
			return completed.err
		}
		if active != "" {
			return runner.ErrCheckpointUploading
		}
		active = r.Checkpoint.ID
		result = make(chan publication, 1)
		cp := *r.Checkpoint
		r.Checkpoint = &cp
		done := result
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := transfer(ctx, token, r)
			done <- publication{cp.Code, cp.Recoverability, err}
		}()
		return runner.ErrCheckpointUploading
	}
	return schedule, func() { cancel(); wg.Wait() }
}
