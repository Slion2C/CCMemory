package codex

import command "agentrepo/internal/agents/command"

// CLI is Codex's launch-time descriptor. Codex reads hooks only from its config
// directory, so it has no process-scoped hook injection.
var CLI = command.CLI{
	Name:         CodexAgent,
	HomeVars:     []command.HomeVar{{Name: "CODEX_HOME"}},
	Entries:      []string{"node_modules/@openai/codex/bin/codex.js"},
	DaemonOptOut: "--no-daemon",
}
