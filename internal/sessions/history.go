package sessions

// History sync protocol limits are shared by the Runner and Hub. The body
// limit applies both to one decoded message and to the sum of all message
// texts in one batch, so a Runner can never produce a batch the Hub must
// reject solely because of its body size.
const (
	MaxHistoryBatchMessages = 200
	MaxHistoryBodyBytes     = 512 << 10
	MaxHistoryBatchBytes    = MaxHistoryBodyBytes
	MaxHistoryWarningCount  = 200
	MaxHistoryWarningBytes  = 64 << 10
)

// Message is one displayable turn decoded from a native record. History
// paging and rendering build on this shape.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
}

// History is one page of a native conversation, decoded for the web API.
//
// Before is the byte cursor of the first record in this page: requesting the
// next page with it returns strictly older records. HasMore reports whether an
// older page exists. Warnings describe records that could not be shown without
// discarding the rest of the page.
type History struct {
	Messages []Message `json:"messages"`
	Before   int64     `json:"before"`
	HasMore  bool      `json:"hasMore"`
	Warnings []string  `json:"warnings"`
	// WarningDetails is the machine-readable companion of Warnings, using the
	// same taxonomy as the catalog scan. It is additive so existing clients
	// that only read warnings keep working.
	WarningDetails []WarningDetail `json:"warningDetails"`
	// SyncState describes the last history batch durably accepted by the Hub.
	// It is omitted for legacy/local-only directory implementations.
	SyncState    *SyncState    `json:"syncState,omitempty"`
	SyncBoundary *SyncBoundary `json:"syncBoundary,omitempty"`
}

// SyncedMessage is one decoded message uploaded from a newline-terminated
// native transcript record. Line offsets make retries idempotent without
// trusting the runner's presentation fields.
type SyncedMessage struct {
	LineOffset    int64  `json:"lineOffset"`
	LineEndOffset int64  `json:"lineEndOffset"`
	MsgIndex      int    `json:"msgIndex"`
	Role          string `json:"role"`
	Kind          string `json:"kind"`
	Text          string `json:"text"`
	Timestamp     string `json:"timestamp,omitempty"`
}

// HistoryCursor is the Hub's durable resume point for one native transcript.
// The file head is part of the cursor because a byte offset is meaningful only
// for the exact file version from which it was read.
type HistoryCursor struct {
	Offset        int64  `json:"offset"`
	FileHeadHash  string `json:"fileHeadHash,omitempty"`
	SyncedRecords int64  `json:"syncedRecords,omitempty"`
}

// SyncBoundary is the durable upload boundary for a session.
type SyncBoundary struct {
	DeviceID        string `json:"deviceId"`
	DeviceName      string `json:"deviceName,omitempty"`
	DeviceOnline    bool   `json:"deviceOnline"`
	CommittedOffset int64  `json:"committedOffset"`
	SyncedRecords   int64  `json:"syncedRecords"`
	SyncedAt        string `json:"syncedAt,omitempty"`
}

// SyncState is kept as an alias-friendly response shape for the web API.
type SyncState = SyncBoundary

// HubEvent carries durable history events (Seq>0) or identity-free transient
// resource invalidations (Seq=0). Only durable events enter the replay log.
type HubEvent struct {
	Seq             int64  `json:"seq"`
	EventType       string `json:"eventType"`
	DeviceID        string `json:"deviceId"`
	SessionKey      string `json:"sessionKey,omitempty"`
	RepoKey         string `json:"repoKey,omitempty"`
	CommittedOffset int64  `json:"committedOffset,omitempty"`
	SyncedRecords   int64  `json:"syncedRecords,omitempty"`
	CreatedAt       string `json:"createdAt"`
}
