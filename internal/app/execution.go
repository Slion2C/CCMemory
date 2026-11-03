package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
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
	find := func(ctx context.Context, r sessions.Run) (sessions.Session, error) {
		items, _, err := source.Snapshot(ctx, r.DeviceID)
		if err != nil {
			return sessions.Session{}, err
		}
		for _, item := range items {
			if item.Key == r.NativeKey {
				return item, nil
			}
		}
		return sessions.Session{}, fmt.Errorf("原生会话尚未就绪，拒绝退化为空白会话")
	}
	return &runner.Executor{Dir: cfg.DataDir, Transport: transport,
		Start: func(ctx context.Context, r sessions.Run) (runner.ManagedProcess, error) {
			item, err := find(ctx, r)
			if err != nil {
				return nil, err
			}
			var job *processjob.Job
			manager.Open = func(self, path string) error {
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
					job.Close()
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
							p.Close()
							return nil, fmt.Errorf("受管启动失败：%s", state.Error)
						}
					}
				}
				select {
				case <-ctx.Done():
					p.Close()
					return nil, ctx.Err()
				case <-deadline.C:
					p.Close()
					return nil, fmt.Errorf("受管启动未确认")
				case <-tick.C:
				}
			}
		},
		Snapshot: func(ctx context.Context, token string, r sessions.Run) (string, error) {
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
	}, nil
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
