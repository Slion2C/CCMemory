package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/runner"
	"agentrepo/internal/terminal"
)

// Process is one supervised Worker + Agent process. It closes all input before
// stop and reports zero active processes only after the OS job is verified.
type Process struct {
	job     *processjob.Job
	manager *terminal.Manager
	id      string
	paused  bool
}

func NewProcess(job *processjob.Job, manager *terminal.Manager, id string) *Process {
	return &Process{job: job, manager: manager, id: id}
}

// SessionID returns the native session identity this launch was started with.
// A new managed session receives a caller-chosen ID before launch for Agents
// that accept one (see sessions.NewSessionIDGenerator), which is what lets a
// shared native store bind the new copy without scanning for a lone session.
func (p *Process) SessionID() string {
	if p.manager == nil {
		return ""
	}
	for _, launch := range p.manager.States() {
		if launch.ID == p.id {
			return launch.NativeSessionID
		}
	}
	return ""
}

// KnownSessionIDs reports whether the launch captured a pre-start native
// session snapshot and returns the session IDs that already existed.
func (p *Process) KnownSessionIDs() (bool, []string) {
	if p.manager == nil {
		return false, nil
	}
	for _, launch := range p.manager.States() {
		if launch.ID == p.id {
			return launch.DiscoveryReady, append([]string(nil), launch.KnownSessionIDs...)
		}
	}
	return false, nil
}

func (p *Process) Pause(ctx context.Context) error {
	if p.paused {
		return nil
	}
	if n, err := p.job.Active(); err == nil && n == 0 {
		p.paused = true
		return nil
	}
	ep, err := p.Endpoint()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+ep.Address+"/pause", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("无法暂停受管终端输入")
	}
	p.paused = true
	return nil
}

func (p *Process) IdleTree() bool { return p.job.IdlePair() }

func (p *Process) CheckpointGate(ctx context.Context) (func(), error) {
	ep, err := p.Endpoint()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+ep.Address+"/checkpoint-gate", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("等待受管终端输入静止")
	}
	return func() { res.Body.Close() }, nil
}

func (p *Process) Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := p.job.Stop(ctx); err != nil {
		return err
	}
	// This is reached only with OS-verified zero descendants, never a timeout
	// or user assertion. Clear the local registry for a later return handoff.
	return p.manager.Acknowledge(p.id)
}

func (p *Process) Close() error { return p.job.Close() }

func (p *Process) StartFailure(cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer p.Close()
	if err := p.job.Stop(ctx); err != nil {
		return errors.Join(cause, err)
	}
	if p.id != "" {
		_ = p.manager.Acknowledge(p.id)
	}
	return &runner.SafeStartError{Err: cause}
}

func (p *Process) Exited() bool {
	for _, s := range p.manager.States() {
		if s.ID == p.id {
			return s.Status == terminal.StatusExited || s.Status == terminal.StatusFailed
		}
	}
	return false
}

// ExitError observes a native failure before a requested stop can change its status.
func (p *Process) ExitError() string {
	for _, state := range p.manager.States() {
		if state.ID == p.id && (state.Status == terminal.StatusExited || state.Status == terminal.StatusFailed) && state.Error != "" {
			message := agentstate.SanitizeProbeText(state.Error)
			if len(message) > 1024 {
				return "Agent 异常退出，请查看终端输出。"
			}
			return message
		}
	}
	return ""
}

// Endpoint exposes the Worker's local control endpoint.
func (p *Process) Endpoint() (terminal.WorkerEndpoint, error) {
	return p.manager.Endpoint(p.id)
}
