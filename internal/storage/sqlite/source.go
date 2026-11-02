package sqlite

import (
	"context"

	sessions "agentrepo/internal/sessions"
)

// Source serves the directory a previous local run stored in SQLite.
// It has nothing to scan, so Refresh is a no-op.
type Source struct {
	Store    *Store
	DeviceID string
}

func (s Source) List(ctx context.Context) ([]sessions.Session, error) {
	return s.Store.ListSessions(ctx, s.DeviceID)
}

func (s Source) Get(ctx context.Context, key string) (sessions.Session, bool, error) {
	return s.Store.Session(ctx, s.DeviceID, key)
}

func (s Source) Roots(ctx context.Context) []sessions.Root {
	roots, err := s.Store.Roots(ctx, s.DeviceID)
	if err != nil {
		return nil
	}
	return roots
}

func (s Source) Refresh(context.Context) (sessions.Snapshot, error) {
	return sessions.Snapshot{}, nil
}
