package agy

import (
	command "agentrepo/internal/agents/command"
)

// Agent is the canonical identifier for the Antigravity CLI adapter.
const Agent = "agy"

// CLI is Antigravity CLI's launch-time descriptor. Root `agy` reads its state
// from <user-home>/.gemini/antigravity-cli and ignores custom home env vars, so
// HomeVars is deliberately empty to avoid mutating USERPROFILE/HOME for
// interactive terminal sessions (see ADR-0008 §2).
var CLI = command.CLI{
	Name: Agent,
}

// NativeHome returns Antigravity CLI's device-wide native home instead of an
// isolated path under root (see ADR-0008 §2). Falls back to root only when the
// user home directory cannot be resolved.
func NativeHome(root string) string {
	if home, err := (State{}).ResolveHome(""); err == nil && home != "" {
		return home
	}
	return root
}
