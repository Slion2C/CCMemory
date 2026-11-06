package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"strings"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/terminal"
	"agentrepo/internal/transport/hubclient"
)

func runnerExecutor(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, workerExecutable string) (*runner.Executor, error) {
	manager, err := terminal.New(cfg.DataDir, claude.Transcript{}, codex.Transcript{})
	if err != nil {
		return nil, err
	}
	if workerExecutable != "" {
		manager.Self = workerExecutable
	}
	manager.Executables["codex"] = cfg.CodexBin
	manager.Executables["claude"] = cfg.ClaudeBin
	find := func(ctx context.Context, r sessions.RunView) (sessions.Session, error) {
		if r.Home != "" {
			roots := []sessions.Root{{Agent: "claude", Home: r.Home}, {Agent: "codex", Home: r.Home}}
			if r.Agent != "" {
				roots = []sessions.Root{{Agent: r.Agent, Home: r.Home}}
			}
			items, _ := sessionfs.New(roots, agents.Transcripts()...).Refresh()
			for _, item := range items {
				if item.Key == r.NativeKey {
					return item, nil
				}
			}
			return sessions.Session{}, fmt.Errorf("指定物理副本的原生会话尚未就绪")
		}
		items, _, err := source.Snapshot(ctx, r.DeviceID)
		if err != nil {
			return sessions.Session{}, err
		}
		for _, item := range items {
			if item.Key == r.NativeKey && (r.Home == "" || item.Home == r.Home) {
				return item, nil
			}
		}
		return sessions.Session{}, fmt.Errorf("原生会话尚未就绪，拒绝退化为空白会话")
	}
	x := &runner.Executor{Dir: cfg.DataDir, Transport: transport,
		Start: func(ctx context.Context, r sessions.RunView) (runner.ManagedProcess, error) {
			var item sessions.Session
			var err error
			if r.Agent != "" && r.Home != "" && r.CWD != "" {
				item = sessions.Session{Key: r.NativeKey, Agent: r.Agent, Home: r.Home, CWD: r.CWD}
				if r.NativeKey != "" {
					item, err = find(ctx, r)
				}
			} else {
				item, err = find(ctx, r)
			}
			if err != nil {
				return nil, &runner.SafeStartError{Err: err, NotCreated: true}
			}
			var job *processjob.Job
			attempted := false
			manager.Open = func(self, path string) error {
				attempted = true
				env := []string{}
				for _, entry := range os.Environ() {
					if !strings.HasPrefix(strings.ToUpper(entry), "AGENTREPO_WORKER_STDIO=") {
						env = append(env, entry)
					}
				}
				var err error
				job, err = processjob.Start(self, []string{"__terminal", path}, append(env, "AGENTREPO_WORKER_STDIO=1"))
				return err
			}
			launch, err := manager.Launch(item.Key, item.Agent, item.ID, item.CWD, item.Home)
			if err != nil {
				if job != nil {
					return nil, (&runnerProcess{job: job, manager: manager, id: launch.ID}).startFailure(err)
				}
				if !attempted {
					return nil, &runner.SafeStartError{Err: err, NotCreated: true}
				}
				return nil, err
			}
			p := &runnerProcess{job: job, manager: manager, id: launch.ID}
			deadline := time.NewTimer(15 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				for _, state := range manager.States() {
					if state.ID == launch.ID {
						if state.Status == terminal.StatusRunning {
							return p, nil
						}
						if state.Status == terminal.StatusFailed || state.Status == terminal.StatusExited {
							return nil, p.startFailure(fmt.Errorf("受管启动失败：%s", state.Error))
						}
					}
				}
				select {
				case <-ctx.Done():
					return nil, p.startFailure(ctx.Err())
				case <-deadline.C:
					return nil, p.startFailure(fmt.Errorf("受管启动未确认"))
				case <-tick.C:
				}
			}
		},
		Snapshot: func(ctx context.Context, token string, r sessions.RunView) (string, error) {
			item, err := find(ctx, r)
			if err != nil {
				return "", err
			}
			client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token}
			result, err := agents.StateEngine().Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
				return client.Upload(ctx, path, hubclient.BlobMeta{Project: item.Project, SessionKey: "device:" + r.DeviceID + ":" + r.NativeKey, Kind: kind})
			})
			return result.ManifestSHA256, err
		},
	}
	x.PrepareTransfer = transferPreparation(cfg, source, x.Snapshot)
	x.BeforeStop = func(ctx context.Context, e sessions.ExecutionView) error {
		t := e.Transfer
		w := gitmeta.ProbeDirectory(ctx, t.Source.DeviceID, t.SourceWorkspace.CWD)
		if err := sessions.CheckTransferWorkspace(w); err != nil {
			return err
		}
		if w.HeadSHA != t.SourceWorkspace.HeadSHA || w.RepoKey != t.SourceWorkspace.RepoKey {
			return fmt.Errorf("源工作区在预检后发生变化，未停止源 Agent")
		}
		return nil
	}
	x.Stream = func(ctx context.Context, token string, claim sessions.RunClaim, p runner.ManagedProcess) error {
		rp, ok := p.(*runnerProcess)
		if !ok {
			return fmt.Errorf("受管终端不存在")
		}
		return transport.Relay(ctx, token, claim, func() (terminal.WorkerEndpoint, error) { return rp.manager.Endpoint(rp.id) })
	}
	x.DeliverInput = func(ctx context.Context, p runner.ManagedProcess, id, text string) error {
		rp, ok := p.(*runnerProcess)
		if !ok {
			return fmt.Errorf("受管输入通道不存在")
		}
		ep, err := rp.manager.Endpoint(rp.id)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(map[string]string{"id": id, "text": text})
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "POST", "http://"+ep.Address+"/input", bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 204 {
			return fmt.Errorf("排队输入未确认（HTTP %d），保留凭据避免重复投递", res.StatusCode)
		}
		return nil
	}
	return x, nil
}

type runnerProcess struct {
	job     *processjob.Job
	manager *terminal.Manager
	id      string
	paused  bool
}

func (p *runnerProcess) Pause(ctx context.Context) error {
	if p.paused {
		return nil
	}
	if n, err := p.job.Active(); err == nil && n == 0 {
		p.paused = true
		return nil
	}
	ep, err := p.manager.Endpoint(p.id)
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
func (p *runnerProcess) idleTree() bool {
	return p.job.IdlePair()
}
func (p *runnerProcess) checkpointGate(ctx context.Context) (func(), error) {
	ep, err := p.manager.Endpoint(p.id)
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

func (p *runnerProcess) Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := p.job.Stop(ctx); err != nil {
		return err
	}
	// This is reached only with OS-verified zero descendants, never a timeout
	// or user assertion. Clear the local registry for a later return handoff.
	return p.manager.Acknowledge(p.id)
}
func (p *runnerProcess) Close() error { return p.job.Close() }

func (p *runnerProcess) startFailure(cause error) error {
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

func (p *runnerProcess) Exited() bool {
	for _, s := range p.manager.States() {
		if s.ID == p.id {
			return s.Status == terminal.StatusExited || s.Status == terminal.StatusFailed
		}
	}
	return false
}

// ExitError observes a native failure before a requested stop can change its status.
func (p *runnerProcess) ExitError() string {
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
