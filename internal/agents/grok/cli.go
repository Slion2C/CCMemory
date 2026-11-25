package grok

import (
	command "agentrepo/internal/agents/command"
)

// Agent is the canonical identifier for the Grok CLI agent.
const Agent = "grok"

// CLI is Grok's launch-time descriptor. Grok resolves its native store from
// GROK_HOME (default <user-home>/.grok), so an AgentRepo-created home can be
// isolated without rewriting USERPROFILE/HOME. SkipDefault keeps the user's
// real installation untouched when the configured home is Grok's own default.
var CLI = command.CLI{
	Name:        Agent,
	HomeVars:    []command.HomeVar{{Name: "GROK_HOME"}},
	SkipDefault: &command.DefaultHome{Env: "GROK_HOME", Fallback: ".grok"},
}

// NativeHome returns root: Grok honours GROK_HOME, so a per-lineage Runner
// home really is the Agent's native home.
func NativeHome(root string) string { return root }

// NativeHomeFiles lists the login and configuration files a Runner may reuse
// from this device's Grok home. They never enter the content store.
func NativeHomeFiles() []string {
	return []string{"auth.json", "config.toml", "mcp_credentials.json"}
}
