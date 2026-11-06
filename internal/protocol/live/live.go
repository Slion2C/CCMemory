// Package live owns the wire constants shared by the Hub validator and the
// Runner planner. It has no behavior and imports no domain package.
package live

const (
	KindProjection = "projection"
	KindDelta      = "delta"

	AuthorityHistoryOnly = "history-only"
	AuthorityPartial     = "partial"

	ProjectionSchema  = "history-projection/v1"
	ProjectionMode    = "history-only"
	ProjectionCASKind = "history-projection"
	DeltaSchema       = "event-delta/v1"
	DeltaMode         = "partial-live"
	DeltaRecoverable  = "partial"
	DeltaCASKind      = "event-delta"
	DeltaScopeKind    = "event-delta-scope"
	DependencyKind    = "event-delta-dep"

	// MaxProjectionRecords and MaxProjectionBytes bound one projection envelope.
	MaxProjectionRecords = 256
	MaxProjectionBytes   = 512 * 1024
	// MaxScopeBytes bounds one sanitized delta scope object.
	MaxScopeBytes = 4 * 1024 * 1024
)

// Fence is the authority a live batch was planned under.
type Fence struct {
	LeaseID           string `json:"leaseId"`
	ClaimEpoch        int64  `json:"claimEpoch"`
	RuntimeGeneration int64  `json:"runtimeGeneration"`
	HeadRecords       int64  `json:"headRecords"`
	HeadHash          string `json:"headHash"`
}

// Cursor is one projection position.
type Cursor struct {
	Offset  int64  `json:"offset"`
	Records int64  `json:"records"`
	Head    string `json:"head"`
}

// Dependency names one companion file by logical path and content digests.
type Dependency struct {
	Logical   string `json:"logical"`
	RawSHA256 string `json:"rawSha256"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}
