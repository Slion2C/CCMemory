package runnerengine

import (
	command "agentrepo/internal/agents/command"
	"context"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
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
	NativeHome(agent, root string) string
	Executable(agent string) string
	CLI(agent string) command.CLI
	InferAgent(id string) string
	Names() []string
}

type Options struct {
	DataDir string
	HubURL  string
	// SharedLockDir is the cross-instance native-session fence shared with Local
	// mode on the same machine.
	SharedLockDir string

	Agents AgentCapabilities

	PairToken  string
	DeviceName string

	// SessionPolicy is the transport policy stamped on lineages this Runner
	// creates. Empty means the historical sync policy; app passes
	// cfg.SessionPolicy from --session-policy.
	SessionPolicy string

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

	State       *agentstate.Engine
	ResumeProbe agentstate.ResumeProbe
	// DeltaInterval is the delta quiet period. It doubles as the live worker
	// master switch: zero disables canonical history flushing, delta uploads,
	// dependency polling, baselines and projection together.
	DeltaInterval     time.Duration
	DeltaBytesPerHour int64
	LiveBootstrap     bool
	// CanonicalInterval is the quiet period before deferred canonical history is
	// flushed. Zero selects livesync.DefaultCanonicalQuiet, or the delta interval
	// when that is even shorter.
	CanonicalInterval time.Duration
	// LiveProjection enables the opt-in history-projection channel. The Hub
	// conversation view renders canonical history, so projection is off unless an
	// operator specifically needs /live/projection or projection search.
	LiveProjection bool
	// AutoListen enables continuous observed-lease observation and observed-lease
	// LiveSync ticks. Default is false (on-demand sync only).
	AutoListen bool
	// PrefixDigests optionally supplies the verified-prefix cache shared by the
	// protocol runner and the live worker. Nil makes NewProtocolRunner create one.
	// Tests that drive either side directly may inject their own instance.
	PrefixDigests *livesync.PrefixDigestCache

	// Handoff is populated by app and bound to this runner's ProtocolRunner
	// for the duration of Run. The handoff engine calls it to stop a managed
	// source session; it never imports runnerengine.
	Handoff *HandoffBridge
}
