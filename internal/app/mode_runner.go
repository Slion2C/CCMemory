package app

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"sync"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/tailnet"
	runner "agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/transport/hubclient"
)

// Runner mode is the device-side process: it owns the native source, the Hub
// transport, checkpoint and handoff engines, and the optional embedded tailnet
// client. It opens no SQLite database.

// startRunnerTailnet opens the embedded node and routes Hub traffic through it.
// A failure is fatal here: --tailnet means the Hub URL is only reachable on the
// tailnet, so silently falling back to the system stack would hide the cause.
func startRunnerTailnet(ctx context.Context, cfg Config) (*tailnet.Node, error) {
	node, err := tailnet.Open(ctx, tailnet.Options{
		Dir:      tailnet.StateDir(cfg.DataDir),
		Hostname: cfg.TailnetHostname,
		Logf:     tailnetLogf,
	})
	if err != nil {
		return nil, err
	}
	hubclient.UseEmbeddedTransport(node.HTTPClient())
	return node, nil
}

func runRunner(ctx context.Context, cfg Config) error {
	if err := validateHubURL(cfg.HubURL); err != nil {
		return err
	}
	// The embedded node must be up before any Hub request is built; every
	// hubclient call then dials through it.
	var tailnetNode *tailnet.Node
	if cfg.Tailnet {
		node, err := startRunnerTailnet(ctx, cfg)
		if err != nil {
			return err
		}
		tailnetNode = node
		defer func() { _ = tailnetNode.Close() }()
	}
	catalog := cfg.agentCatalog()
	roots := catalog.Roots()
	adapterMap := map[string]sessions.TranscriptAdapter{}
	for _, adapter := range catalog.Transcripts() {
		adapterMap[adapter.Name()] = adapter
	}
	source := &runnerengine.Source{Roots: roots, Transcripts: catalog.Transcripts(), Dir: cfg.DataDir, NativeHome: catalog.NativeHome}
	transport := &hubclient.ControlClient{HubURL: cfg.HubURL}
	executor, err := runnerExecutor(cfg, source, transport, cfg.WorkerExecutable)
	if err != nil {
		return err
	}
	protocolSource := source.ProtocolView()
	checkpoints := checkpointengine.New(checkpointengine.Options{
		DataDir:          cfg.DataDir,
		HubURL:           cfg.HubURL,
		State:            cfg.recoveryEngine(),
		TurnEnded:        catalog.TurnEnded,
		Source:           protocolSource,
		Adapters:         adapterMap,
		Workspaces:       workspaceSnapshotAdapter{},
		Bundles:          codeBundleAdapter{},
		ResumeProbe:      cfg.resumeProbe,
		Transport:        transport,
		Snapshots:        transport,
		WorkspaceRef:     runnerengine.WorkspaceRef,
		PublishWorkspace: gitcheckpoint.Publish,
		PublishLFS:       gitcheckpoint.PushLFS,
		WorkspacePolicy:  cfg.WorkspacePolicy,
		TestUpload:       testCheckpointUploadHook,
	})
	handoffStop := &runnerengine.HandoffBridge{}
	runnerReady := make(chan struct{})
	var runnerReadyOnce sync.Once
	markReady := func() {
		runnerReadyOnce.Do(func() { close(runnerReady) })
		if cfg.Ready != nil {
			cfg.Ready(Info{Kind: Runner})
		}
	}
	engine := runnerengine.New(runnerengine.Options{
		DataDir: cfg.DataDir, HubURL: cfg.HubURL, SharedLockDir: cfg.SharedLockDir,
		PairToken: cfg.PairToken, DeviceName: cfg.DeviceName,
		RefreshInterval: cfg.RefreshInterval, CheckpointInterval: cfg.CheckpointInterval,
		Source: source, Transport: transport, Executor: executor, Adapters: adapterMap,
		Agents:             catalog,
		Ready:              markReady,
		Checkpoints:        checkpointService{engine: checkpoints},
		CheckpointRestorer: checkpointRestorer{},
		Quiescence: func(r runner.ProtocolReceipt) runnerengine.Quiescence {
			if process, _ := r.CaptureProcess.(*runnerengine.Process); process != nil {
				return captureQuiescence{receipt: r, turnEnded: cfg.agentCatalog().TurnEnded}
			}
			return nil
		},
		SessionAcquisition: cfg.SessionAcquisition,
		State:              cfg.recoveryEngine(),
		ResumeProbe:        cfg.resumeProbe,
		DeltaInterval:      cfg.DeltaInterval,
		CanonicalInterval:  cfg.CanonicalInterval,
		DeltaBytesPerHour:  cfg.DeltaBytesPerHour,
		LiveBootstrap:      cfg.LiveBootstrap,
		LiveProjection:     cfg.LiveProjection,
		AutoListen:         cfg.AutoListen,
		Handoff:            handoffStop,
		// The CLI policy is frozen into every lineage this Runner creates.
		SessionPolicy: cfg.SessionPolicy,
	})

	device := &handoffRunner{
		dataDir: cfg.DataDir, client: transport,
		engine: cfg.recoveryEngine(),
		source: source,
		stop:   handoffStop, ready: runnerReady,
	}
	device.adapters = cfg.agentCatalog().Handoff(agentcatalog.HandoffDeps{
		DataDir:  cfg.DataDir,
		Token:    device.token,
		Upload:   transport,
		Download: device.summaryContent,
		Engine:   cfg.recoveryEngine(),
		Environ:  os.Environ,
	})
	handoffEngine := handoffengine.New(handoffengine.Options{
		Tasks:     device,
		Preflight: device,
		Stop:      device,
		Snapshot:  &handoffSnapshotter{dataDir: cfg.DataDir, engine: cfg.recoveryEngine()},
		Summarize: device,
		Target:    device,
		Report:    device,
	})
	handoffCtx, cancelHandoff := context.WithCancel(ctx)
	defer cancelHandoff()
	handoffDone := make(chan struct{})
	go func() {
		defer close(handoffDone)
		if err := handoffEngine.Run(handoffCtx); err != nil {
			log.Printf("交接引擎停止：%v", err)
		}
	}()
	runErr := engine.Run(ctx)
	cancelHandoff()
	<-handoffDone
	return runErr
}

func validateHubURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("无效的 Hub 地址：%s", raw)
	}
	return nil
}
