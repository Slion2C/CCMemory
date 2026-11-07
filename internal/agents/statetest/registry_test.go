package statetest

import . "agentrepo/internal/agents"

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/sessionfs"
)

func transcriptFor(name string) (sessions.TranscriptAdapter, bool) {
	for _, a := range Transcripts() {
		if a.Name() == name {
			return a, true
		}
	}
	return nil, false
}

func testStateEngine() *agentstate.Engine {
	return agentstate.New(claude.State{}, codex.State{}, testAdapter{})
}

func newCatalog(roots []sessions.Root) *sessionfs.Catalog {
	return sessionfs.New(roots, Transcripts()...)
}
func readHistory(s sessions.Session, before int64) (sessions.History, error) {
	return sessionfs.ReadHistory(s, before, Transcripts()...)
}
