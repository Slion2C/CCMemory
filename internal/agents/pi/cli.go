package pi

import (
	command "agentrepo/internal/agents/command"
)

// Agent is the canonical identifier for the Pi coding agent CLI
// (@earendil-works/pi-coding-agent).
const Agent = "pi"

// CLI is Pi's launch-time descriptor. Pi resolves its whole native store from
// PI_CODING_AGENT_DIR (default <user-home>/.pi/agent), so an AgentRepo-created
// home can be isolated without rewriting USERPROFILE/HOME. The session
// directory variable is unset: Pi's default layout is
// <home>/sessions/--<encoded-cwd>--/, and setting a custom directory flattens
// every session into one folder that native resume and discovery do not expect.
// SkipDefault keeps the user's real installation untouched when the configured
// home is Pi's own default.
var CLI = command.CLI{
	Name:        Agent,
	HomeVars:    []command.HomeVar{{Name: "PI_CODING_AGENT_DIR"}},
	Unset:       []string{"PI_CODING_AGENT_SESSION_DIR"},
	SkipDefault: &command.DefaultHome{Env: "PI_CODING_AGENT_DIR", Fallback: ".pi/agent"},
	Entries:     []string{"node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js"},
}

// NativeHome returns root: Pi honours PI_CODING_AGENT_DIR, so a per-lineage
// Runner home really is the Agent's native home (see ADR-0009 §2).
func NativeHome(root string) string { return root }

// NativeHomeFiles lists the login and model configuration files a Runner may
// reuse from this device's Pi home. They never enter the content store.
func NativeHomeFiles() []string {
	return []string{"auth.json", "settings.json", "models-store.json"}
}
