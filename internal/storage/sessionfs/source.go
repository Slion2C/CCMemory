package sessionfs

import (
	"context"

	sessions "agentrepo/internal/sessions"
)

// HistoryReader reads a transcript from the local filesystem.
type HistoryReader struct{ Adapters []sessions.TranscriptAdapter }

func (h HistoryReader) History(_ context.Context, s sessions.Session, before int64) (sessions.History, error) {
	return ReadHistory(s, before, h.Adapters...)
}

// Source scans the native homes. Refresh returns the scanned snapshot;
// the service is what persists it, so a source never writes SQLite.
type Source struct {
	Catalog   *Catalog
	Directory interface {
		List(context.Context) ([]sessions.Session, error)
		Get(context.Context, string) (sessions.Session, bool, error)
	}
}

func (s Source) List(ctx context.Context) ([]sessions.Session, error) {
	if s.Directory != nil {
		return s.Directory.List(ctx)
	}
	return s.Catalog.List(), nil
}

func (s Source) Get(ctx context.Context, key string) (sessions.Session, bool, error) {
	if s.Directory != nil {
		return s.Directory.Get(ctx, key)
	}
	item, ok := s.Catalog.Get(key)
	return item, ok, nil
}

func (s Source) Roots(context.Context) []sessions.Root {
	out := make([]sessions.Root, len(s.Catalog.Roots))
	copy(out, s.Catalog.Roots)
	return out
}

func (s Source) Refresh(context.Context) (sessions.Snapshot, error) {
	items, warnings := s.Catalog.Refresh()
	return sessions.Snapshot{
		Sessions: items,
		Roots:    append([]sessions.Root(nil), s.Catalog.Roots...),
		Warnings: warnings,
		Details:  s.Catalog.WarningDetails(),
		Scanned:  true,
	}, nil
}
