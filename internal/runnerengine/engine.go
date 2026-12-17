package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
)

// Engine owns one Runner lifecycle. The composition root builds Options and
// calls Run; it does not need to know the scan, protocol or live tick order.
type Engine struct {
	opts Options
}

func New(opts Options) *Engine { return &Engine{opts: opts} }

func (e *Engine) Run(ctx context.Context) (runErr error) {
	cfg := e.opts
	if cfg.Source == nil || cfg.Transport == nil {
		return errors.New("Runner 缺少会话源或控制连接")
	}
	if cfg.CheckpointInterval < 0 {
		cfg.CheckpointInterval = 0
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("无法创建数据目录：%w", err)
	}
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock(); _ = lock.Close() }()
	ctx, cancelRunner := context.WithCancel(ctx)
	defer cancelRunner()
	control, err := startRunnerControl(cfg.DataDir, cancelRunner)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, control.finish(runErr)) }()
	if cfg.PairToken == "" && !runner.HasToken(cfg.DataDir) {
		log.Print("Runner 未配置配对码或设备令牌，不会连接 Hub。")
		if cfg.Ready != nil {
			cfg.Ready()
		}
		<-ctx.Done()
		log.Print("Runner 已停止")
		return nil
	}
	if cfg.HubURL == "" {
		return errors.New("缺少 Hub 地址")
	}
	bins := make([]runner.AgentBin, 0)
	if cfg.Agents != nil {
		for _, name := range cfg.Agents.Names() {
			bins = append(bins, runner.AgentBin{CLI: cfg.Agents.CLI(name), Bin: cfg.Agents.Executable(name)})
		}
	}
	client := &runner.Client{
		Source:          cfg.Source,
		RefreshInterval: cfg.RefreshInterval,
		Transport:       cfg.Transport,
		DataDir:         cfg.DataDir,
		PairToken:       cfg.PairToken,
		DeviceName:      cfg.DeviceName,
		AgentBins:       bins,
		RedactText:      redact.Text,
		Executor:        cfg.Executor,
	}
	protocolSource := cfg.Source.ProtocolView()
	client.Protocol = NewProtocolRunner(Options{
		DataDir:            cfg.DataDir,
		SharedLockDir:      cfg.SharedLockDir,
		Agents:             cfg.Agents,
		State:              cfg.State,
		SessionAcquisition: cfg.SessionAcquisition,
		Checkpoints:        cfg.Checkpoints,
		Quiescence:         cfg.Quiescence,
		SessionPolicy:      cfg.SessionPolicy,
		DeltaInterval:      cfg.DeltaInterval,
	}, protocolSource, cfg.Transport, cfg.Executor, cfg.Adapters)
	client.Protocol.CheckpointInterval = cfg.CheckpointInterval
	client.ScanReport = func(ctx context.Context, token, deviceID, runtimeID string) error {
		rt := client.Protocol.Runtime()
		if rt.DeviceID == "" {
			rt = lineage.Runtime{DeviceID: deviceID, ID: runtimeID, MachineID: deviceID}
		}
		return ReportListeningInventory(ctx, protocolSource, cfg.Transport, token, rt)
	}
	if cfg.Handoff != nil {
		cfg.Handoff.bind(client.Protocol.StopForHandoff)
		defer cfg.Handoff.unbind()
	}
	schedule, closeJobs := ConfigureCheckpointJobs(ctx, client.Protocol)
	// Fallback only: BeforeClose below runs inside client.Run's defer, before
	// Protocol.Close releases the runtime, and already converges these jobs.
	defer closeJobs()
	ConfigureHubRunner(Options{
		DataDir: cfg.DataDir, HubURL: cfg.HubURL,
		Agents: cfg.Agents, State: cfg.State,
		CheckpointRestorer: cfg.CheckpointRestorer,
		AutoListen:         cfg.AutoListen,
	}, client.Protocol, protocolSource, cfg.Transport, cfg.Executor, schedule)
	// Bodies wait for the live worker's delta schedule only when that worker runs.
	// Otherwise canonical history would never advance.
	client.Protocol.DeferBodies = cfg.DeltaInterval > 0
	var live *LiveSync
	liveCtx, cancelLive := context.WithCancel(ctx)
	defer cancelLive()
	if cfg.DeltaInterval > 0 {
		live = NewLiveSync(Options{
			DataDir: cfg.DataDir, HubURL: cfg.HubURL, Agents: cfg.Agents, State: cfg.State,
			DeltaInterval: cfg.DeltaInterval, DeltaBytesPerHour: cfg.DeltaBytesPerHour,
			LiveBootstrap: cfg.LiveBootstrap, CanonicalInterval: cfg.CanonicalInterval,
			LiveProjection: cfg.LiveProjection, AutoListen: cfg.AutoListen,
		}, client.Protocol, protocolSource, cfg.Transport, cfg.Adapters)
		client.Protocol.Live = live.Offer
		go live.Run(liveCtx)
	}
	var joinOnce sync.Once
	var joinErr error
	client.BeforeClose = func() error {
		// Maintenance passes and checkpoint transfers are application workers too.
		// Converge them here, strictly before client.Run's Protocol.Close writes the
		// final evidence and releases the runtime: a deferred closeJobs used to run
		// after the runtime was already gone and could cancel the final upload.
		closeJobs()
		joinOnce.Do(func() {
			cancelLive()
			if live != nil {
				select {
				case <-live.Done():
					joinErr = live.preparationShutdownError()
				case <-time.After(5 * time.Second):
					joinErr = errors.New("live worker did not join before shutdown")
				}
			}
		})
		return joinErr
	}
	log.Print("Runner 正在连接 Hub")
	err = client.Run(ctx, func() {
		if cfg.Ready != nil {
			cfg.Ready()
		}
	})
	if workerErr := client.BeforeClose(); workerErr != nil {
		return errors.Join(err, workerErr)
	}
	if !client.Protocol.LocalStopped {
		return errors.Join(err, client.ShutdownError, errors.New("runner local shutdown remains unconfirmed"))
	}
	// Hub failures leave durable local evidence for replay, not an invented failure to stop.
	return err
}
