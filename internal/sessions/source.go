package sessions

import (
	"context"
)

// source is where the session directory comes from. Local mode scans the
// native homes through the catalog; hub mode serves the snapshot a previous
// local run persisted. A future runner source can fetch the same shape over
// RPC, so nothing above this interface may assume a local file.
type Source interface {
	List(ctx context.Context) ([]Session, error)
	Get(ctx context.Context, key string) (Session, bool, error)
	Roots(ctx context.Context) []Root
	Refresh(ctx context.Context) (Snapshot, error)
}

// Snapshot is one source refresh. Scanned is false for a source that has
// nothing to scan; the service then keeps the stored directory untouched.
type Snapshot struct {
	Sessions []Session
	Roots    []Root
	Warnings []string
	Details  []WarningDetail
	Scanned  bool
}

// content reads one page of a session transcript. Local files satisfy this
// today; a remote runner will supply another implementation.
type HistoryReader interface {
	History(ctx context.Context, s Session, before int64) (History, error)
}

// LegacyAnnotations supplies the read-only legacy import snapshot and source identity.
type LegacyAnnotations interface {
	Path() string
	Read() (map[string]Annotation, string, error)
}

// RepositorySupport supplies optional probing and device liveness at assembly.
// The session module owns when refresh happens, not Git process execution.
type RepositorySupport struct {
	Enrich    func(context.Context, string, []Session) ([]Session, []RepoWorkspace)
	Online    func(string) bool
	Refreshed func()
}
