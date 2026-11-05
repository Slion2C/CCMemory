package app

import (
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/sessions"
)

// nativeSessionOccupied probes the actual native ID, never the opaque catalog key.
// Probe errors leave occupancy unknown; only a proven holder blocks a launch.
func nativeSessionOccupied(home string, item sessions.Session) bool {
	if home == "" || item.Agent != codex.CodexAgent || item.ID == "" {
		return false
	}
	held, err := codex.WriterHold(codex.WriterLockPath(home, item.ID))
	return err == nil && held
}
