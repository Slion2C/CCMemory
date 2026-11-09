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

// BlockKind classifies one decoded block so a structured view can render it as
// a message, a tool card, a plan or a question without parsing the native
// record again. An empty Kind keeps the legacy plain-text shape, so older Hub
// rows and pure-text records stay valid.
type BlockKind string

const (
	BlockText            BlockKind = "text"
	BlockToolCall        BlockKind = "tool_call"
	BlockToolResult      BlockKind = "tool_result"
	BlockPlan            BlockKind = "plan"
	BlockQuestion        BlockKind = "question"
	BlockApprovalRequest BlockKind = "approval_request"
	BlockSystemNotice    BlockKind = "system_notice"
)

// TurnState is the coarse activity of one Agent turn, derived from the tail of
// a native transcript when no hook reported it.
type TurnState string

const (
	TurnIdle             TurnState = "idle"
	TurnThinking         TurnState = "thinking"
	TurnRunningTool      TurnState = "running_tool"
	TurnAwaitingApproval TurnState = "awaiting_approval"
	TurnAwaitingInput    TurnState = "awaiting_input"
)

// DiffFileSummary is the bounded, previewable summary of one changed file.
// Preview never carries the full patch: the terminal and the canonical history
// remain the authoritative copy of large output.
type DiffFileSummary struct {
	Path      string `json:"path"`
	Additions int    `json:"additions,omitempty"`
	Deletions int    `json:"deletions,omitempty"`
	Preview   string `json:"preview,omitempty"`
}

// PlanStep is one entry of an Agent-authored task list.
type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

// QuestionItem is one structured question an Agent asked the operator.
type QuestionItem struct {
	Header  string   `json:"header,omitempty"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options,omitempty"`
}

// StructuredMeta is the optional GUI metadata of one decoded block. It is
// additive and omitted when empty, so a plain transcript costs nothing extra.
type StructuredMeta struct {
	Kind        BlockKind         `json:"kind"`
	CallID      string            `json:"callId,omitempty"`
	ToolName    string            `json:"toolName,omitempty"`
	Summary     string            `json:"summary,omitempty"`
	IsError     bool              `json:"isError,omitempty"`
	BodyOmitted bool              `json:"bodyOmitted,omitempty"`
	Files       []DiffFileSummary `json:"files,omitempty"`
	Plan        []PlanStep        `json:"plan,omitempty"`
	Questions   []QuestionItem    `json:"questions,omitempty"`
}

// Message is one displayable turn decoded from a native record. History
// paging and rendering build on this shape.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
	// Meta is the structured view of the same block. It is nil for plain
	// text and for records decoded by an older Runner.
	Meta *StructuredMeta `json:"meta,omitempty"`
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
	LineOffset    int64           `json:"lineOffset"`
	LineEndOffset int64           `json:"lineEndOffset"`
	MsgIndex      int             `json:"msgIndex"`
	Role          string          `json:"role"`
	Kind          string          `json:"kind"`
	Text          string          `json:"text"`
	Timestamp     string          `json:"timestamp,omitempty"`
	Meta          *StructuredMeta `json:"meta,omitempty"`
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
