package agentcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"agentrepo/internal/agents/command"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

// Agent is one native Agent the product supports. Every method is a real
// variation point between Agents; optional behaviour returns a zero value.
type Agent interface {
	Name() string
	Display() string
	DefaultHomeDir() string
	LegacyHomeFlag() string
	LegacyBinFlag() string
	// MatchTokens identify legacy records whose Agent field is empty.
	MatchTokens() []string
	// Fallback marks the descriptor used when no token matches.
	Fallback() bool

	Transcript() sessions.TranscriptAdapter
	State() agentstate.Adapter
	// NativeHome maps an isolated home directory chosen by AgentRepo to the
	// directory used as this Agent's native home.
	NativeHome(root string) string
	// IsolatedRunnerHome reports whether AgentRepo gives each lineage its own
	// runner home. A device-wide store (OpenCode) returns false, and its
	// configured home wins over the runner path.
	IsolatedRunnerHome() bool
	TurnEnded(raw []byte) bool
	HistoryBase(path string) (string, error)
	Occupied(home string, item sessions.Session) bool
	WriterLockPath(home, sessionID string) string
	WriterHeld(path string) (bool, error)
	RecoveryRewriteData(manifest agentstate.Manifest) (json.RawMessage, error)
	TextOnlyRecordType(typ string) bool
	HomeFiles() []string

	HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole
	HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole
}

// AgentConfig is one Agent's per-device executable and native home. An empty
// Home disables that Agent's discovery; CLI defaults fill it before app sees
// the config, while tests may deliberately leave it empty.
type AgentConfig struct {
	Home string
	Bin  string
}

// Config is the catalogue configuration keyed by Agent name.
type Config struct {
	Agents map[string]AgentConfig
}

// NewConfig returns an empty configuration.
func NewConfig() Config { return Config{Agents: map[string]AgentConfig{}} }

// Set records one Agent's explicit home and bin.
func (c Config) Set(name, home, bin string) {
	if c.Agents == nil {
		c.Agents = map[string]AgentConfig{}
	}
	c.Agents[name] = AgentConfig{Home: home, Bin: bin}
}

// Get returns one Agent's configuration.
func (c Config) Get(name string) AgentConfig {
	if c.Agents == nil {
		return AgentConfig{}
	}
	return c.Agents[name]
}

// DefaultConfig resolves each descriptor's default home using its state
// adapter's ResolveHome(""). Only the CLI uses it; app tests that construct
// Config directly keep empty homes disabled.
func DefaultConfig(_ string) Config {
	return defaultConfigForAgents(DefaultAgents())
}

func defaultConfigForAgents(agents []Agent) Config {
	cfg := NewConfig()
	for _, agent := range agents {
		state := agent.State()
		if state == nil {
			continue
		}
		home, err := state.ResolveHome("")
		if err != nil || home == "" {
			continue
		}
		cfg.Set(agent.Name(), home, "")
	}
	return cfg
}

// HandoffDeps are the runtime capabilities the catalogue needs to build the
// per-Agent handoff adapters. app supplies them once.
type HandoffDeps struct {
	DataDir   string
	Token     func() (string, bool)
	Upload    handoffadapter.SummaryUploader
	Download  func(ctx context.Context, token, id string) (handoff.SummaryContent, error)
	Engine    *agentstate.Engine
	Environ   func() []string
	Timeout   time.Duration
	MaxOutput int64
}

// Catalog is the single Agent catalogue.
type Catalog struct {
	agents   []Agent
	byName   map[string]Agent
	config   Config
	fallback Agent
	state    *agentstate.Engine
}

type configurable interface {
	withConfig(AgentConfig) Agent
}

// New builds a catalogue. Empty agents selects DefaultAgents.
func New(cfg Config, agents []Agent) *Catalog {
	if len(agents) == 0 {
		agents = DefaultAgents()
	}
	configured := make([]Agent, 0, len(agents))
	for _, agent := range agents {
		if cAgent, ok := agent.(configurable); ok {
			agent = cAgent.withConfig(cfg.Get(agent.Name()))
		}
		configured = append(configured, agent)
	}
	c := &Catalog{
		agents: configured,
		byName: make(map[string]Agent, len(configured)),
		config: cfg,
	}
	adapters := make([]agentstate.Adapter, 0, len(configured))
	for _, agent := range configured {
		c.byName[agent.Name()] = agent
		adapters = append(adapters, agent.State())
		if agent.Fallback() {
			c.fallback = agent
		}
	}
	if c.fallback == nil && len(configured) > 0 {
		c.fallback = configured[0]
	}
	c.state = agentstate.New(adapters...)
	return c
}

// Default returns the built-in catalogue with no explicit homes or bins.
func Default() *Catalog { return New(NewConfig(), nil) }

// Agents returns the descriptors in catalogue order.
func (c *Catalog) Agents() []Agent { return c.agents }

// Names returns every supported Agent name in catalogue order.
func (c *Catalog) Names() []string {
	out := make([]string, 0, len(c.agents))
	for _, agent := range c.agents {
		out = append(out, agent.Name())
	}
	return out
}

// Supported reports whether name is in the catalogue.
func (c *Catalog) Supported(name string) bool {
	_, ok := c.byName[name]
	return ok
}

// Display returns the user-facing name, falling back to the raw id.
func (c *Catalog) Display(name string) string {
	if agent, ok := c.byName[name]; ok && agent.Display() != "" {
		return agent.Display()
	}
	return name
}

// InferAgent resolves a legacy record whose Agent field is empty.
func (c *Catalog) InferAgent(id string) string {
	for _, agent := range c.agents {
		for _, token := range agent.MatchTokens() {
			if token != "" && strings.Contains(id, token) {
				return agent.Name()
			}
		}
	}
	if c.fallback != nil {
		return c.fallback.Name()
	}
	return ""
}

// Config returns one Agent's explicit configuration.
func (c *Catalog) Config(name string) AgentConfig { return c.config.Get(name) }

// Roots returns the enabled native homes in catalogue order.
func (c *Catalog) Roots() []sessions.Root {
	roots := make([]sessions.Root, 0, len(c.agents))
	for _, agent := range c.agents {
		if home := c.config.Get(agent.Name()).Home; home != "" {
			roots = append(roots, sessions.Root{Agent: agent.Name(), Home: home})
		}
	}
	return roots
}

// Transcripts returns every Agent's transcript adapter.
func (c *Catalog) Transcripts() []sessions.TranscriptAdapter {
	out := make([]sessions.TranscriptAdapter, 0, len(c.agents))
	for _, agent := range c.agents {
		out = append(out, agent.Transcript())
	}
	return out
}

// StateEngine returns the shared native-state engine built from every
// descriptor's state adapter.
func (c *Catalog) StateEngine() *agentstate.Engine { return c.state }

// Adapters returns every descriptor's state adapter, for callers that need a
// different engine policy (for example the opt-in attachment closure).
func (c *Catalog) Adapters() []agentstate.Adapter {
	out := make([]agentstate.Adapter, 0, len(c.agents))
	for _, agent := range c.agents {
		out = append(out, agent.State())
	}
	return out
}

// StateEngineWithAttachments builds the opt-in v2 state engine with the same
// Agent set.
func (c *Catalog) StateEngineWithAttachments(policy agentstate.AttachmentPolicy) (*agentstate.Engine, error) {
	return agentstate.NewWithAttachmentPolicy(policy, c.Adapters()...)
}

// CLI returns one Agent's executable descriptor. An unknown name yields a
// descriptor that carries only the name, so Resolve reports a readable error.
func (c *Catalog) CLI(name string) command.CLI {
	if agent, ok := c.byName[name]; ok {
		return agent.State().CLI()
	}
	return command.CLI{Name: name}
}

// Executable returns one Agent's configured binary, or "".
func (c *Catalog) Executable(name string) string { return c.config.Get(name).Bin }

// Home returns one Agent's configured native home, or "".
func (c *Catalog) Home(name string) string { return c.config.Get(name).Home }

// NativeHome maps a home directory AgentRepo chose for agent to the directory
// that Agent actually uses. An isolated Agent maps the runner path into its own
// tree; a device-wide Agent uses its configured home when one is set, because
// its state is not per-lineage. An unknown agent returns root unchanged.
func (c *Catalog) NativeHome(agent, root string) string {
	a, ok := c.byName[agent]
	if !ok {
		return root
	}
	if !a.IsolatedRunnerHome() {
		if home := c.config.Get(agent).Home; home != "" {
			return home
		}
	}
	return a.NativeHome(root)
}

// HomeFiles returns the login/configuration files a Runner may reuse.
func (c *Catalog) HomeFiles(name string) []string {
	if agent, ok := c.byName[name]; ok {
		return agent.HomeFiles()
	}
	return nil
}

// TurnEnded reports whether a native record marks the end of a turn.
func (c *Catalog) TurnEnded(name string, raw []byte) bool {
	if agent, ok := c.byName[name]; ok {
		return agent.TurnEnded(raw)
	}
	return false
}

// HistoryBase returns the canonical history_base JSON for an Agent.
func (c *Catalog) HistoryBase(path, name string) (string, error) {
	if agent, ok := c.byName[name]; ok {
		return agent.HistoryBase(path)
	}
	return "", nil
}

// Occupied reports whether another native client holds the session.
func (c *Catalog) Occupied(home string, item sessions.Session) bool {
	if agent, ok := c.byName[item.Agent]; ok {
		return agent.Occupied(home, item)
	}
	return false
}

// WriterLockPath returns the native writer lock path for a session, or "" when
// the Agent cannot detect another native writer.
func (c *Catalog) WriterLockPath(agent, home, id string) string {
	if a, ok := c.byName[agent]; ok {
		return a.WriterLockPath(home, id)
	}
	return ""
}

// WriterHeld reports whether another native client holds the writer lock at path.
func (c *Catalog) WriterHeld(agent, path string) (bool, error) {
	if a, ok := c.byName[agent]; ok {
		return a.WriterHeld(path)
	}
	return false, nil
}

// RecoveryRewriteData returns the adapter-owned rewrite parameters derived from
// a server-side manifest for text-only recovery verification.
func (c *Catalog) RecoveryRewriteData(manifest agentstate.Manifest) (json.RawMessage, error) {
	if agent, ok := c.byName[manifest.Agent]; ok {
		return agent.RecoveryRewriteData(manifest)
	}
	return nil, fmt.Errorf("%w: unsupported agent %q", agentstate.ErrUnsupported, manifest.Agent)
}

// TextOnlyRecordType reports whether typ is an accepted top-level transcript
// record type for agent under text-only recovery verification.
func (c *Catalog) TextOnlyRecordType(agent, typ string) bool {
	if a, ok := c.byName[agent]; ok {
		return a.TextOnlyRecordType(typ)
	}
	return false
}

// HandoffCatalog exposes only handoff-capable Agents while keeping the
// catalogue's display labels.
type HandoffCatalog struct {
	catalog *Catalog
	capable map[string]bool
}

func (h HandoffCatalog) Supported(agent string) bool { return h.capable[agent] }
func (h HandoffCatalog) Display(agent string) string { return h.catalog.Display(agent) }

// HandoffAgents returns the subset of Agents that implement at least one
// handoff role for Hub-side validation.
func (c *Catalog) HandoffAgents() HandoffCatalog {
	capable := make(map[string]bool, len(c.agents))
	for _, agent := range c.agents {
		cfg := c.config.Get(agent.Name())
		if agent.HandoffSource(cfg, HandoffDeps{}) != nil || agent.HandoffTarget(cfg, HandoffDeps{}) != nil {
			capable[agent.Name()] = true
		}
	}
	return HandoffCatalog{catalog: c, capable: capable}
}

// Handoff builds the registry from every descriptor. app supplies runtime
// dependencies once; adding an Agent does not touch app's handoff wiring.
func (c *Catalog) Handoff(deps HandoffDeps) *handoffadapter.Registry {
	sources := make([]handoffadapter.SourceRole, 0, len(c.agents))
	targets := make([]handoffadapter.TargetRole, 0, len(c.agents))
	infos := make([]handoffadapter.AgentInfo, 0, len(c.agents))
	for _, agent := range c.agents {
		cfg := c.config.Get(agent.Name())
		source := agent.HandoffSource(cfg, deps)
		if source != nil {
			sources = append(sources, source)
		}
		target := agent.HandoffTarget(cfg, deps)
		if target != nil {
			targets = append(targets, target)
		}
		if source != nil || target != nil {
			infos = append(infos, handoffadapter.AgentInfo{Name: agent.Name(), Display: agent.Display()})
		}
	}
	return handoffadapter.NewRegistry(sources, targets, infos)
}
