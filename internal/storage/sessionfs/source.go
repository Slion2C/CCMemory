package sessionfs

import (
	"context"
	"fmt"
	"time"

	sessions "agentrepo/internal/sessions"
)

const defaultHistoryMaterializeTimeout = 10 * time.Second

// HistoryReader reads a transcript from the local filesystem.
type HistoryReader struct {
	Adapters   []sessions.TranscriptAdapter
	DerivedDir string
}

func (h HistoryReader) History(ctx context.Context, s sessions.Session, before int64) (sessions.History, error) {
	var matWarnings []sessions.Warning
	if h.DerivedDir != "" && s.Home != "" && s.ID != "" {
		for _, a := range h.Adapters {
			if a.Name() == s.Agent {
				if m, ok := a.(sessions.TranscriptMaterializer); ok {
					if ctx == nil {
						ctx = context.Background()
					}
					matCtx, cancel := context.WithTimeout(ctx, defaultHistoryMaterializeTimeout)
					ws, err := m.MaterializeSession(matCtx, s.Home, DerivedRoot(h.DerivedDir, s.Agent, s.Home), s.ID)
					cancel()
					matWarnings = append(matWarnings, ws...)
					if err != nil {
						matWarnings = append(matWarnings, sessions.Warning{
							Detail: fmt.Sprintf("%s: 同步派生会话失败，沿用上次结果：%v", s.Agent, err),
						})
					}
				}
				break
			}
		}
	}
	history, err := ReadHistory(s, before, h.Adapters...)
	if len(matWarnings) > 0 {
		appendWarnings(&history, matWarnings...)
	}
	return history, err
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
