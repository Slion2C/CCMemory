package sessionfs

import (
	agents "agentrepo/internal/agents"
	sessions "agentrepo/internal/sessions"
)

func newCatalogForTest(roots []sessions.Root) *Catalog { return New(roots, agents.Transcripts()...) }

func readHistoryForTest(s sessions.Session, before int64) (sessions.History, error) {
	return ReadHistory(s, before, agents.Transcripts()...)
}
