package agents

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

func TurnEnded(agent string, record []byte) bool {
	switch agent {
	case "codex":
		return codex.TurnEnded(record)
	case "claude":
		return claude.TurnEnded(record)
	}
	return false
}
func Transcripts() []sessions.TranscriptAdapter {
	return []sessions.TranscriptAdapter{claude.Transcript{}, codex.Transcript{}}
}

// HistoryBase returns the canonical history_base JSON for an Agent, or "" when
// the Agent has none.
func HistoryBase(path, agent string) (string, error) {
	switch agent {
	case "codex":
		return codex.HistoryBase(path)
	}
	return "", nil
}

// NativeSessionOccupied reports whether another native client holds the session.
// Only a proven holder returns true; a probe error is treated as unknown.
func NativeSessionOccupied(home string, item sessions.Session) bool {
	switch item.Agent {
	case "codex":
		return codex.NativeSessionOccupied(home, item)
	}
	return false
}

// NativeHomeFiles lists the login and configuration files a Runner may reuse
// for an Agent.
func NativeHomeFiles(agent string) []string {
	switch agent {
	case "codex":
		return codex.NativeHomeFiles()
	case "claude":
		return claude.NativeHomeFiles()
	}
	return nil
}

// StateEngine is the v1 engine: it default-denies every structured local
// attachment reference and only reads or writes v1 manifests.
func StateEngine() *agentstate.Engine { return agentstate.New(claude.State{}, codex.State{}) }

// StateEngineWithAttachments is the opt-in v2 engine. The caller must supply
// the explicit allowed roots and limits; a zero policy is rejected.
func StateEngineWithAttachments(policy agentstate.AttachmentPolicy) (*agentstate.Engine, error) {
	return agentstate.NewWithAttachmentPolicy(policy, claude.State{}, codex.State{})
}
