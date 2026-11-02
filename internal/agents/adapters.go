package agents

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

func Transcripts() []sessions.TranscriptAdapter {
	return []sessions.TranscriptAdapter{claude.Transcript{}, codex.Transcript{}}
}

func StateEngine() *agentstate.Engine { return agentstate.New(claude.State{}, codex.State{}) }
