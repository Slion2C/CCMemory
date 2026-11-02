package sqlite

import (
	"context"

	sessions "agentrepo/internal/sessions"
)

// Source serves the directory a previous local run stored in SQLite.
// It has nothing to scan, so Refresh is a no-op.
type Source struct {
	Store     *Store
	DeviceID  string
	LocalOnly bool
}

func (s Source) List(ctx context.Context) ([]sessions.Session, error) {
	if !s.LocalOnly {
		return s.Store.ListActiveSessions(ctx)
	}
	items, err := s.Store.ListSessions(ctx, s.DeviceID)
	for i := range items {
		items[i].DeviceID = s.DeviceID
	}
	return items, err
}

func (s Source) Get(ctx context.Context, key string) (sessions.Session, bool, error) {
	if !s.LocalOnly {
		return s.Store.ActiveSession(ctx, key)
	}
	item, ok, err := s.Store.Session(ctx, s.DeviceID, key)
	item.DeviceID = s.DeviceID
	return item, ok, err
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
