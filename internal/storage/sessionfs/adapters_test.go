package sessionfs

import (
	"agentrepo/internal/agentcatalog"
	sessions "agentrepo/internal/sessions"
)

func newCatalogForTest(roots []sessions.Root) *Catalog {
	return New(roots, agentcatalog.Default().Transcripts()...)
}

func readHistoryForTest(s sessions.Session, before int64) (sessions.History, error) {
	return ReadHistory(s, before, agentcatalog.Default().Transcripts()...)
}
