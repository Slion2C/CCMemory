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

func StateEngine() *agentstate.Engine { return agentstate.New(claude.State{}, codex.State{}) }
