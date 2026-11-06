// Package live owns the wire constants shared by the Hub validator and the
// Runner planner. It has no behavior and imports no domain package.
package live

const (
	KindProjection = "projection"
	KindDelta      = "delta"

	AuthorityHistoryOnly = "history-only"
	AuthorityPartial     = "partial"

	ProjectionSchema   = "history-projection/v1"
	ProjectionMode     = "history-only"
	ProjectionCASKind  = "history-projection"
	DeltaSchema        = "event-delta/v1"
	DeltaMode          = "partial-live"
	DeltaRecoverable   = "partial"
	DeltaCASKind       = "event-delta"
	DeltaScopeKind     = "event-delta-scope"
	DependencyKind     = "event-delta-dep"

	// MaxProjectionRecords and MaxProjectionBytes bound one projection envelope.
	MaxProjectionRecords = 256
	MaxProjectionBytes   = 512 * 1024
	// MaxScopeBytes bounds one sanitized delta scope object.
	MaxScopeBytes = 4 * 1024 * 1024
)
