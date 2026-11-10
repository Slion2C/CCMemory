package handoffadapter

import (
	"context"
	"fmt"
	"sync"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

// SourceRole is one Agent's source adapter: the engine's Summarizer port plus
// the identity and probe the registry dispatches on.
type SourceRole interface {
	Agent() string
	Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome
	Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error)
}

// TargetRole is one Agent's target adapter.
type TargetRole interface {
	Agent() string
	Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome
	CreateTarget(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error)
}

// AgentInfo is the display catalogue app supplies. The registry stays
// Agent-neutral: it knows only the entries it is given.
type AgentInfo struct {
	Name    string
	Display string
}

// Registry dispatches each handoff to the source Agent's summarizer and the
// target Agent's creator. It is the only Agent lookup in the device path.
type Registry struct {
	sources  map[string]SourceRole
	targets  map[string]TargetRole
	agents   map[string]AgentInfo
	createMu sync.Mutex
}

// NewRegistry builds a registry from the adapters and display catalogue app
// chose.
func NewRegistry(sources []SourceRole, targets []TargetRole, agents []AgentInfo) *Registry {
	registry := &Registry{
		sources: make(map[string]SourceRole, len(sources)),
		targets: make(map[string]TargetRole, len(targets)),
		agents:  make(map[string]AgentInfo, len(agents)),
	}
	for _, source := range sources {
		if source != nil {
			registry.sources[source.Agent()] = source
		}
	}
	for _, target := range targets {
		if target != nil {
			registry.targets[target.Agent()] = target
		}
	}
	for _, agent := range agents {
		if agent.Name != "" {
			registry.agents[agent.Name] = agent
		}
	}
	return registry
}

// NewCatalog builds a display-only registry for Hub mode, where no device
// adapters exist but the supported Agent list must match what a Runner can
// implement.
func NewCatalog(agents []AgentInfo) *Registry {
	return NewRegistry(nil, nil, agents)
}

// Supported reports whether agent is a handoff-capable Agent.
func (r *Registry) Supported(agent string) bool {
	_, ok := r.agents[agent]
	return ok
}

// Display returns the user-facing Agent name, falling back to the raw id.
func (r *Registry) Display(agent string) string {
	if info, ok := r.agents[agent]; ok && info.Display != "" {
		return info.Display
	}
	return agent
}

// Summarize dispatches by the record's source Agent.
func (r *Registry) Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error) {
	adapter, ok := r.sources[task.Handoff.SourceAgent]
	if !ok {
		return handoff.Summary{}, fmt.Errorf("%w：不支持的源 Agent %q", handoff.ErrSummaryInvalid, task.Handoff.SourceAgent)
	}
	return adapter.Summarize(ctx, task)
}

// CreateTarget serializes the irreversible native-session creation and
// dispatches by the record's target Agent. Serialization is registry-wide so
// two polls can never both create a target regardless of Agent.
func (r *Registry) CreateTarget(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	r.createMu.Lock()
	defer r.createMu.Unlock()
	adapter, ok := r.targets[task.Handoff.TargetAgent]
	if !ok {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：不支持的目标 Agent %q", handoffengine.ErrTargetUnavailable, task.Handoff.TargetAgent)
	}
	return adapter.CreateTarget(ctx, task)
}

// ProbeSource verifies the source Agent's summary capability.
func (r *Registry) ProbeSource(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	if adapter, ok := r.sources[task.Handoff.SourceAgent]; ok {
		return adapter.Probe(ctx, task)
	}
	return failedPreflight("不支持的源 Agent：" + task.Handoff.SourceAgent)
}

// ProbeTarget verifies the target Agent's creation capability.
func (r *Registry) ProbeTarget(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	if adapter, ok := r.targets[task.Handoff.TargetAgent]; ok {
		return adapter.Probe(ctx, task)
	}
	return failedPreflight("不支持的目标 Agent：" + task.Handoff.TargetAgent)
}

var (
	_ handoffengine.Summarizer    = (*Registry)(nil)
	_ handoffengine.TargetCreator = (*Registry)(nil)
)
