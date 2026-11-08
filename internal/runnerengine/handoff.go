package runnerengine

import (
	"context"
	"errors"
	"sync"

	"agentrepo/internal/runner"
)

// ErrHandoffUnavailable means the Runner lifecycle has not bound its stop
// capability yet, or has already released it.
var ErrHandoffUnavailable = errors.New("Runner 交接停止能力尚未就绪")

// HandoffBridge exposes the managed-session stop to the handoff engine without
// making that engine import runnerengine. app creates the bridge, passes it in
// Options and calls StopForHandoff; the engine binds the live ProtocolRunner.
type HandoffBridge struct {
	mu   sync.Mutex
	stop func(context.Context, string) (runner.HandoffStop, error)
}

// StopForHandoff stops the lineage's managed run and returns its stop proof.
func (b *HandoffBridge) StopForHandoff(ctx context.Context, lineageID string) (runner.HandoffStop, error) {
	if b == nil {
		return runner.HandoffStop{}, ErrHandoffUnavailable
	}
	b.mu.Lock()
	stop := b.stop
	b.mu.Unlock()
	if stop == nil {
		return runner.HandoffStop{}, ErrHandoffUnavailable
	}
	return stop(ctx, lineageID)
}

func (b *HandoffBridge) bind(stop func(context.Context, string) (runner.HandoffStop, error)) {
	b.mu.Lock()
	b.stop = stop
	b.mu.Unlock()
}

func (b *HandoffBridge) unbind() {
	b.mu.Lock()
	b.stop = nil
	b.mu.Unlock()
}
