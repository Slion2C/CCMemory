package runnerengine

import (
	command "agentrepo/internal/agents/command"
	"context"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// CheckpointRestorer restores a legacy bundle-only checkpoint into a target
// worktree. The concrete adapter is checkpointengine; app injects it so the two
// engines never import each other.
type CheckpointRestorer interface {
	RestoreBound(ctx context.Context, download func(context.Context, string, string) error, scratch string, cp lineage.Checkpoint, cwd string) error
}

// Quiescence is the managed-process boundary a checkpoint capture needs.
type Quiescence interface {
	Acquire(ctx context.Context, item sessions.Session) (gateCtx context.Context, release func(), err error)
	StillIdle(item sessions.Session) bool
}

// Checkpoints is the checkpoint capability the protocol runner drives. App
// injects the concrete checkpoint engine.
type Checkpoints interface {
	Capture(ctx context.Context, r runner.ProtocolReceipt, mode string, legacy bool, gate Quiescence) (lineage.Checkpoint, error)
	Publish(ctx context.Context, token string, r runner.ProtocolReceipt) error
}

// Options are the Runner-side paths and Hub endpoint the engine needs. It is
// intentionally smaller than app.Config; test-only hooks are added as the
// engine's Run loop moves here.
// AgentCapabilities is the catalogue surface the Runner needs. app injects the
// concrete catalogue; the engine never imports app or a global Agent list.
type AgentCapabilities interface {
	Transcripts() []sessions.TranscriptAdapter
	StateEngine() *agentstate.Engine
	HistoryBase(path, agent string) (string, error)
	Occupied(home string, item sessions.Session) bool
	HomeFiles(agent string) []string
	Home(agent string) string
	Executable(agent string) string
	CLI(agent string) command.CLI
	InferAgent(id string) string
	Names() []string
}

type Options struct {
	DataDir string
	HubURL  string

	Agents AgentCapabilities

	PairToken  string
	DeviceName string

	CodexHome  string
	ClaudeHome string
	CodexBin   string
	ClaudeBin  string

	RefreshInterval    time.Duration
	CheckpointInterval time.Duration

	Source    *Source
	Transport *hubclient.ControlClient
	Executor  *runner.Executor
	Adapters  map[string]sessions.TranscriptAdapter
	Ready     func()

	Checkpoints        Checkpoints
	CheckpointRestorer CheckpointRestorer
	Quiescence         func(runner.ProtocolReceipt) Quiescence
	SessionAcquisition func(context.Context, sessions.RunView, runner.ManagedProcess) (string, error)

	State             *agentstate.Engine
	ResumeProbe       agentstate.ResumeProbe
	DeltaInterval     time.Duration
	DeltaBytesPerHour int64
	LiveBootstrap     bool

	// Handoff is populated by app and bound to this runner's ProtocolRunner
	// for the duration of Run. The handoff engine calls it to stop a managed
	// source session; it never imports runnerengine.
	Handoff *HandoffBridge
}
