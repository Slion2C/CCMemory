package sessionfs

import (
	"context"

	"agentrepo/internal/sessions"
)

// WorkspaceScanner combines a local catalog with an injected Git metadata probe.
type WorkspaceScanner struct {
	Catalog *Catalog
	Enrich  func(context.Context, string, []sessions.Session) ([]sessions.Session, []sessions.RepoWorkspace)
}

func (s WorkspaceScanner) Snapshot(ctx context.Context, deviceID string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	items, _ := s.Catalog.Refresh()
	items, workspaces := s.Enrich(ctx, deviceID, items)
	return items, workspaces, nil
}
