package app

import (
	"context"
	"fmt"
	"time"

	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
)

// captureQuiescence adapts the supervised runner process to the checkpoint
// engine's managed-process boundary.
type captureQuiescence struct {
	receipt   runner.ProtocolReceipt
	turnEnded func(agent string, raw []byte) bool
}

func (q captureQuiescence) Acquire(ctx context.Context, item sessions.Session) (context.Context, func(), error) {
	process, _ := q.receipt.CaptureProcess.(*runnerengine.Process)
	if process == nil {
		return nil, nil, fmt.Errorf("等待受管空闲边界")
	}
	if !process.IdleTree() || !checkpointengine.TurnEnded(item, q.turnEnded) {
		return nil, nil, fmt.Errorf("等待 Agent 回合结束及子进程静止")
	}
	gateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	release, err := process.CheckpointGate(gateCtx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return gateCtx, func() { release(); cancel() }, nil
}

func (q captureQuiescence) StillIdle(item sessions.Session) bool {
	process, _ := q.receipt.CaptureProcess.(*runnerengine.Process)
	return process != nil && process.IdleTree() && checkpointengine.TurnEnded(item, q.turnEnded)
}
