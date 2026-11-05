package app

import (
	"context"
	"sync"

	"agentrepo/internal/runner"
)

// One Git/CAS transfer and one maintenance pass may run while the control
// connection continues heartbeats, stop processing, and observation.
func configureCheckpointJobs(parent context.Context, p *runner.ProtocolRunner) (func(func(context.Context)), func()) {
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
	finished := map[string]error{}
	var active string
	var result chan error
	p.Publish = func(call context.Context, token string, r runner.ProtocolReceipt) error {
		if r.Checkpoint.Workspace == nil {
			return transfer(call, token, r)
		}
		if active != "" {
			select {
			case err := <-result:
				finished[active] = err
				active = ""
			default:
			}
		}
		if err, ok := finished[r.Checkpoint.ID]; ok {
			delete(finished, r.Checkpoint.ID)
			return err
		}
		if active != "" {
			return runner.ErrCheckpointUploading
		}
		active = r.Checkpoint.ID
		result = make(chan error, 1)
		done := result
		wg.Add(1)
		go func() {
			defer wg.Done()
			done <- transfer(ctx, token, r)
		}()
		return runner.ErrCheckpointUploading
	}
	return schedule, func() { cancel(); wg.Wait() }
}
