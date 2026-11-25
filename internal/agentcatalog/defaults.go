package agentcatalog

// DefaultAgents is the built-in catalogue. Adding an Agent means implementing
// Agent in one file and appending it here; no other package learns the name.
func DefaultAgents() []Agent {
	return []Agent{claudeAgent{}, codexAgent{}, opencodeAgent{}, agyAgent{}, piAgent{}, grokAgent{}}
}
