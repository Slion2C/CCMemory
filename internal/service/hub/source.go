package hub

import (
	"context"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/hubdb"
	"agentrepo/internal/repository/local"
)

// source is where the session directory comes from. Local mode scans the
// native homes through the catalog; hub mode serves the snapshot a previous
// local run persisted. A future runner source can fetch the same shape over
// RPC, so nothing above this interface may assume a local file.
type source interface {
	List(ctx context.Context) ([]model.Session, error)
	Get(ctx context.Context, key string) (model.Session, bool, error)
	Roots(ctx context.Context) []model.Root
	Refresh(ctx context.Context) (scanSnapshot, error)
}

// scanSnapshot is one source refresh. Scanned is false for a source that has
// nothing to scan; the service then keeps the stored directory untouched.
type scanSnapshot struct {
	Sessions []model.Session
	Roots    []model.Root
	Warnings []string
	Details  []model.WarningDetail
	Scanned  bool
}

// content reads one page of a session transcript. Local files satisfy this
// today; a remote runner will supply another implementation.
type content interface {
	History(ctx context.Context, s model.Session, before int64) (model.History, error)
}

// fileContent reads a transcript from the local filesystem.
type fileContent struct{}

func (fileContent) History(_ context.Context, s model.Session, before int64) (model.History, error) {
	return local.ReadHistory(s, before)
}

// catalogSource scans the native homes. Refresh returns the scanned snapshot;
// the service is what persists it, so a source never writes SQLite.
type catalogSource struct {
	catalog *local.Catalog
	store   *hubdb.Store
}

func (s catalogSource) List(ctx context.Context) ([]model.Session, error) {
	items, err := s.store.ListSessions(ctx, s.store.DeviceID())
	for i := range items {
		items[i].DeviceID = s.store.DeviceID()
	}
	return items, err
}

func (s catalogSource) Get(ctx context.Context, key string) (model.Session, bool, error) {
	item, ok, err := s.store.Session(ctx, s.store.DeviceID(), key)
	item.DeviceID = s.store.DeviceID()
	return item, ok, err
}

func (s catalogSource) Roots(context.Context) []model.Root {
	out := make([]model.Root, len(s.catalog.Roots))
	copy(out, s.catalog.Roots)
	return out
}

func (s catalogSource) Refresh(context.Context) (scanSnapshot, error) {
	items, warnings := s.catalog.Refresh()
	return scanSnapshot{
		Sessions: items,
		Roots:    append([]model.Root(nil), s.catalog.Roots...),
		Warnings: warnings,
		Details:  s.catalog.WarningDetails(),
		Scanned:  true,
	}, nil
}

// persistedSource serves the directory a previous local run stored in SQLite.
// It has nothing to scan, so Refresh is a no-op.
type persistedSource struct {
	store    *hubdb.Store
	deviceID string
}

func (s persistedSource) List(ctx context.Context) ([]model.Session, error) {
	return s.store.ListActiveSessions(ctx)
}

func (s persistedSource) Get(ctx context.Context, key string) (model.Session, bool, error) {
	return s.store.ActiveSession(ctx, key)
}

func (s persistedSource) Roots(ctx context.Context) []model.Root {
	roots, err := s.store.Roots(ctx, s.deviceID)
	if err != nil {
		return nil
	}
	return roots
}

func (s persistedSource) Refresh(context.Context) (scanSnapshot, error) {
	return scanSnapshot{}, nil
}

var (
	_ source  = catalogSource{}
	_ source  = persistedSource{}
	_ content = fileContent{}
)
