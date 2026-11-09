package app

import (
	"context"
	"fmt"
	"sync"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

// handoffAgentDisplayNames is the single supported-Agent catalogue. The Hub
// and lineage validate against this value through the handoffAdapters methods
// below; neither package carries its own Agent list. Adding an Agent means
// adding its adapters and this display entry.
var handoffAgentDisplayNames = map[string]string{
	claude.Agent:     "Claude",
	codex.CodexAgent: "Codex",
}

// newHandoffAgentCatalog is the Hub's view of the same catalogue. Hub mode has
// no device adapters, but it must expose exactly the Agents a Runner can
// implement, so it uses this registry with no adapters registered.
func newHandoffAgentCatalog() *handoffAdapters {
	return &handoffAdapters{}
}

// Supported reports whether agent is a handoff-capable Agent.
func (a *handoffAdapters) Supported(agent string) bool {
	_, ok := handoffAgentDisplayNames[agent]
	return ok
}

// Display returns the user-facing Agent name recorded in target titles.
func (a *handoffAdapters) Display(agent string) string {
	if display, ok := handoffAgentDisplayNames[agent]; ok {
		return display
	}
	return agent
}

// sourceAdapter summarizes one source Agent. Implementations own their Agent's
// native format and CLI; the engine and the Hub only see Agent-neutral ports.
type sourceAdapter interface {
	Agent() string
	Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error)
	// Probe verifies this device can run the source Agent's summary before the
	// source session is stopped.
	Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome
}

// targetAdapter creates and probes one target Agent's native session.
type targetAdapter interface {
	Agent() string
	Create(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error)
	// Probe verifies the target Agent is usable before the source session is
	// stopped.
	Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome
}

// handoffAdapters dispatches each handoff to the source Agent's summarizer and
// the target Agent's creator. It is the only Agent lookup in the device path:
// no other app, Hub or lineage code branches on Agent names.
type handoffAdapters struct {
	sources  map[string]sourceAdapter
	targets  map[string]targetAdapter
	createMu sync.Mutex
}

func newHandoffAdapters(sources []sourceAdapter, targets []targetAdapter) *handoffAdapters {
	registry := &handoffAdapters{
		sources: make(map[string]sourceAdapter, len(sources)),
		targets: make(map[string]targetAdapter, len(targets)),
	}
	for _, adapter := range sources {
		if adapter == nil {
			continue
		}
		registry.sources[adapter.Agent()] = adapter
	}
	for _, adapter := range targets {
		if adapter == nil {
			continue
		}
		registry.targets[adapter.Agent()] = adapter
	}
	return registry
}

// Summarize dispatches by the record's source Agent.
func (a *handoffAdapters) Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error) {
	adapter, ok := a.sources[task.Handoff.SourceAgent]
	if !ok {
		return handoff.Summary{}, fmt.Errorf("%w：不支持的源 Agent %q", handoff.ErrSummaryInvalid, task.Handoff.SourceAgent)
	}
	return adapter.Summarize(ctx, task)
}

// CreateTarget serializes the irreversible native-session creation and
// dispatches by the record's target Agent. Serialization is registry-wide so
// two polls can never both create a target regardless of Agent.
func (a *handoffAdapters) CreateTarget(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	a.createMu.Lock()
	defer a.createMu.Unlock()
	adapter, ok := a.targets[task.Handoff.TargetAgent]
	if !ok {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：不支持的目标 Agent %q", handoffengine.ErrTargetUnavailable, task.Handoff.TargetAgent)
	}
	return adapter.Create(ctx, task)
}

// ProbeSource verifies the source Agent's summary capability.
func (a *handoffAdapters) ProbeSource(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	adapter, ok := a.sources[task.Handoff.SourceAgent]
	if !ok {
		return failedPreflight("不支持的源 Agent：" + task.Handoff.SourceAgent)
	}
	return adapter.Probe(ctx, task)
}

// ProbeTarget verifies the target Agent's creation capability.
func (a *handoffAdapters) ProbeTarget(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	adapter, ok := a.targets[task.Handoff.TargetAgent]
	if !ok {
		return failedPreflight("不支持的目标 Agent：" + task.Handoff.TargetAgent)
	}
	return adapter.Probe(ctx, task)
}

var (
	_ handoffengine.Summarizer    = (*handoffAdapters)(nil)
	_ handoffengine.TargetCreator = (*handoffAdapters)(nil)
)
