package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/terminal"
	"agentrepo/internal/transport/hubclient"
)

// agentTranscript returns one Agent's transcript adapter from the catalogue.
func agentTranscript(cfg Config, agent string) sessions.TranscriptAdapter {
	for _, adapter := range cfg.agentCatalog().Transcripts() {
		if adapter.Name() == agent {
			return adapter
		}
	}
	return nil
}

// runnerTerminalManager builds the launch registry of a Runner. Every Agent
// executable comes from the catalogue, which merged --agent-bin/--agent-home
// over the legacy per-Agent flags; hard-coding codex/claude here used to drop
// a generic --agent-bin mapping on the Runner process-launch path.
func runnerTerminalManager(cfg Config) (*terminal.Manager, error) {
	manager, err := terminal.New(cfg.DataDir, cfg.commandAdapters()...)
	if err != nil {
		return nil, err
	}
	agentEnv, err := agentEnvironment(cfg)
	if err != nil {
		return nil, err
	}
	manager.AgentEnv = agentEnv
	// The Runner shares its native homes with Local mode on this machine, so the
	// cross-instance fence must name this side as the Runner.
	manager.SharedLockDir = cfg.SharedLockDir
	manager.OwnerMode = terminal.OwnerModeRunner
	cfg.configureTerminal(manager)
	return manager, nil
}

func runnerExecutor(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, workerExecutable string) (*runner.Executor, error) {
	manager, err := runnerTerminalManager(cfg)
	if err != nil {
		return nil, err
	}
	if workerExecutable != "" {
		manager.Self = workerExecutable
	}
	// The Manager's Open hook is a field on the shared launch registry. Runner
	// starts are serialised by runner.Executor today, but installing the hook and
	// calling Launch must be one critical section anyway: two concurrent starts
	// would otherwise overwrite the closure that captures this start's process
	// job and could launch the same session through another start's hook. The
	// per-session reservation in Manager.Launch still refuses a second live
	// worker for the same native copy.
	var startMu sync.Mutex
	find := func(ctx context.Context, r sessions.RunView) (sessions.Session, error) {
		if r.Home != "" {
			catalog := cfg.agentCatalog()
			var roots []sessions.Root
			if r.Agent != "" {
				roots = []sessions.Root{{Agent: r.Agent, Home: r.Home}}
			} else {
				for _, name := range catalog.Names() {
					roots = append(roots, sessions.Root{Agent: name, Home: r.Home})
				}
			}
			cat := sessionfs.New(roots, catalog.Transcripts()...)
			cat.DerivedDir = sessionfs.DerivedBase(cfg.DataDir)
			items, _ := cat.Refresh()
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
				log.Printf("Runner 受管启动未创建进程：%v", err)
				return nil, &runner.SafeStartError{Err: err, NotCreated: true}
			}
			var job *processjob.Job
			var creationErr error
			attempted := false
			startMu.Lock()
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
				creationErr = err
				return err
			}
			// A managed launch of a new session gets a caller-chosen identity when
			// the Agent accepts one, so a shared native store (OpenCode) can still
			// bind the new copy without guessing which session it created. For
			// shared-home Agents without pre-assigned IDs (Antigravity), capture
			// the pre-launch native session IDs so DiscoverNew can isolate the
			// newly created session.
			if item.ID == "" {
				if generator, ok := agentTranscript(cfg, item.Agent).(sessions.NewSessionIDGenerator); ok {
					if id, ok := generator.NewSessionID(); ok {
						item.ID = id
					}
				} else if item.Home != "" {
					manager.SnapshotNative = func() ([]sessions.Session, error) {
						cat := sessionfs.New([]sessions.Root{{Agent: item.Agent, Home: item.Home}}, cfg.agentCatalog().Transcripts()...)
						cat.DerivedDir = sessionfs.DerivedBase(cfg.DataDir)
						items, _ := cat.Refresh()
						return items, nil
					}
				}
			}
			launch, err := manager.Launch(item.Key, item.Agent, item.ID, item.CWD, item.Home)
			startMu.Unlock()
			if err != nil {
				if job != nil {
					return nil, (runnerengine.NewProcess(job, manager, launch.ID)).StartFailure(err)
				}
				var notCreated *processjob.NotCreatedError
				if !attempted || errors.As(creationErr, &notCreated) {
					return nil, &runner.SafeStartError{Err: err, NotCreated: true}
				}
				return nil, err
			}
			p := runnerengine.NewProcess(job, manager, launch.ID)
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
							return nil, p.StartFailure(fmt.Errorf("受管启动失败：%s", state.Error))
						}
					}
				}
				select {
				case <-ctx.Done():
					return nil, p.StartFailure(ctx.Err())
				case <-deadline.C:
					return nil, p.StartFailure(fmt.Errorf("受管启动未确认"))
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
			result, err := cfg.recoveryEngine().Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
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
		rp, ok := p.(*runnerengine.Process)
		if !ok {
			return fmt.Errorf("受管终端不存在")
		}
		return transport.Relay(ctx, token, claim, func() (terminal.WorkerEndpoint, error) { return rp.Endpoint() })
	}
	x.DeliverInput = func(ctx context.Context, p runner.ManagedProcess, id, text string) error {
		rp, ok := p.(*runnerengine.Process)
		if !ok {
			return fmt.Errorf("受管输入通道不存在")
		}
		ep, err := rp.Endpoint()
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
