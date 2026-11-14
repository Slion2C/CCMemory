package app

import (
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/transport/hubclient"
)

// runnerProtocol mirrors the production wiring for app integration tests after
// the protocol runner moved into runnerengine.
func runnerProtocol(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, x *runner.Executor, adapters map[string]sessions.TranscriptAdapter) *runner.ProtocolRunner {
	checkpoints := checkpointengine.New(checkpointengine.Options{
		DataDir:          cfg.DataDir,
		HubURL:           cfg.HubURL,
		State:            cfg.recoveryEngine(),
		TurnEnded:        cfg.agentCatalog().TurnEnded,
		Source:           source,
		Adapters:         adapters,
		Workspaces:       workspaceSnapshotAdapter{},
		Bundles:          codeBundleAdapter{},
		ResumeProbe:      cfg.resumeProbe,
		Transport:        transport,
		Snapshots:        transport,
		WorkspaceRef:     runnerengine.WorkspaceRef,
		PublishWorkspace: gitcheckpoint.Publish,
		TestUpload:       testCheckpointUploadHook,
	})
	return runnerengine.NewProtocolRunner(runnerengine.Options{
		DataDir:            cfg.DataDir,
		Agents:             cfg.agentCatalog(),
		State:              cfg.recoveryEngine(),
		CodexHome:          cfg.CodexHome,
		SessionAcquisition: cfg.SessionAcquisition,
		Checkpoints:        checkpointService{engine: checkpoints},
		Quiescence: func(r runner.ProtocolReceipt) runnerengine.Quiescence {
			if process, _ := r.CaptureProcess.(*runnerengine.Process); process != nil {
				return captureQuiescence{receipt: r, turnEnded: cfg.agentCatalog().TurnEnded}
			}
			return nil
		},
	}, source, transport, x, adapters)
}
