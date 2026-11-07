// Package live owns the wire constants shared by the Hub validator and the
// Runner planner. It has no behavior and imports no domain package.
package live

import (
	"encoding/json"

	kernel "agentrepo/internal/kernel"
)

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

// ProjectionRecord is the JSON shape of one projected record.
type ProjectionRecord struct {
	RecordID  string                 `json:"recordId"`
	Offset    int64                  `json:"offset"`
	EndOffset int64                  `json:"endOffset"`
	RawHash   string                 `json:"rawHash"`
	Omitted   bool                   `json:"omitted,omitempty"`
	Messages  []kernel.SyncedMessage `json:"messages"`
}

// ProjectionManifest is the envelope uploaded as one CAS object.
type ProjectionManifest struct {
	Schema       string             `json:"schema"`
	Mode         string             `json:"mode"`
	Canonical    bool               `json:"canonical"`
	Recoverable  bool               `json:"recoverable"`
	BatchID      string             `json:"batchId"`
	SourceKey    string             `json:"sourceKey"`
	Generation   int64              `json:"generation"`
	FileHead     string             `json:"fileHeadHash"`
	Rebase       bool               `json:"rebase"`
	Identity     string             `json:"identity,omitempty"`
	PrefixSHA256 string             `json:"prefixSha256,omitempty"`
	Fence        Fence              `json:"fence"`
	Start        Cursor             `json:"start"`
	End          Cursor             `json:"end"`
	Records      []ProjectionRecord `json:"records"`
}

func (b ProjectionManifest) Empty() bool { return len(b.Records) == 0 && !b.Rebase }

func (b ProjectionManifest) Marshal() ([]byte, error) { return json.Marshal(b) }

// DeltaManifest describes one delta envelope.
type DeltaManifest struct {
	Schema            string       `json:"schema"`
	Mode              string       `json:"mode"`
	Canonical         bool         `json:"canonical"`
	Recoverable       string       `json:"recoverable"`
	BatchID           string       `json:"batchId"`
	LineageID         string       `json:"lineageId"`
	CopyID            string       `json:"copyId"`
	BaseManifest      string       `json:"baseManifest"`
	BaseOffset        int64        `json:"baseOffset"`
	FromOffset        int64        `json:"fromOffset"`
	ToOffset          int64        `json:"toOffset"`
	FromPrefix        string       `json:"fromPrefixSha256"`
	FileHeadHash      string       `json:"fileHeadHash"`
	RawSHA256         string       `json:"rawSha256"`
	RawSize           int64        `json:"rawSize"`
	ScopeSHA256       string       `json:"scopeSha256"`
	ScopeSize         int64        `json:"scopeSize"`
	DependencyUpdates []Dependency `json:"dependencyUpdates,omitempty"`
	Fence             Fence        `json:"fence"`
}
