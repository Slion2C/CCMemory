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

// StateEngine is the v1 engine: it default-denies every structured local
// attachment reference and only reads or writes v1 manifests.
func StateEngine() *agentstate.Engine { return agentstate.New(claude.State{}, codex.State{}) }

// StateEngineWithAttachments is the opt-in v2 engine. The caller must supply
// the explicit allowed roots and limits; a zero policy is rejected.
func StateEngineWithAttachments(policy agentstate.AttachmentPolicy) (*agentstate.Engine, error) {
	return agentstate.NewWithAttachmentPolicy(policy, claude.State{}, codex.State{})
}
