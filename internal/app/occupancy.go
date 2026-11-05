package app

import (
	"strings"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/sessions"
)

// nativeSessionOccupied reports whether another Codex client currently holds the writer
// lock of the session this run would resume. Codex takes that lock for the lifetime of a
// client, so holding it means the same thread is already open elsewhere. Only the local
// startup path can check it: a hub-managed run uses an isolated home, where no other
// client holds a lock.
//
// A probe error is reported as not occupied, so an unreadable lock directory never blocks
// a launch. The caller keeps the launch reason distinguishable through its own state.
func nativeSessionOccupied(home string, view sessions.RunView) bool {
	if home == "" {
		return false
	}
	agent, id, ok := strings.Cut(view.NativeKey, ":")
	if !ok || agent != codex.CodexAgent || id == "" {
		return false
	}
	held, err := codex.WriterHold(codex.WriterLockPath(home, id))
	return err == nil && held
}
