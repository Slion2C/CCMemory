package app

import (
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/handoffadapter"
)

// handoffAgentInfos is the single supported-Agent catalogue. Hub mode and the
// device adapters both read it, so the advertised list and the implemented list
// cannot drift.
func handoffAgentInfos() []handoffadapter.AgentInfo {
	return []handoffadapter.AgentInfo{
		{Name: claude.Agent, Display: "Claude"},
		{Name: codex.CodexAgent, Display: "Codex"},
	}
}

// newHandoffAgentCatalog is the Hub's view of the same catalogue. Hub mode has
// no device adapters, but it must expose exactly the Agents a Runner can
// implement.
func newHandoffAgentCatalog() *handoffadapter.Registry {
	return handoffadapter.NewCatalog(handoffAgentInfos())
}
