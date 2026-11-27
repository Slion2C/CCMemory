// Package kernel owns shared protocol and catalog value types. It has no
// dependency on storage, transport or the composition root.
package kernel

import (
	"encoding/json"
	"time"
)

// Session is one native Agent conversation, described by the shared web API
// contract.
type Session struct {
	DeviceID   string    `json:"deviceId,omitempty"`
	DeviceName string    `json:"deviceName,omitempty"`
	RepoKey    string    `json:"repoKey,omitempty"`
	RepoName   string    `json:"repoName,omitempty"`
	LocalOnly  bool      `json:"localOnly"`
	Key        string    `json:"key"`
	ID         string    `json:"id"`
	Agent      string    `json:"agent"`
	Title      string    `json:"title"`
	CWD        string    `json:"cwd"`
	Project    string    `json:"project"`
	Updated    time.Time `json:"updated"`
	Size       int64     `json:"size"`
	Favorite   bool      `json:"favorite"`
	Hidden     bool      `json:"hidden"`
	// SyncKey is the un-namespaced storage key used by Hub history rows.
	// It is deliberately omitted from the browser contract.
	SyncKey string `json:"-"`

	// File and Home are internal handles for later history/terminal tickets and
	// are deliberately not serialized.
	File string `json:"-"`
	Home string `json:"-"`
	// Derived marks a transcript materialized from a store that has no native
	// file. Its file is a rebuildable cache, so the physical-copy identity must
	// come from the session key, never from the file's OS identity.
	Derived bool `json:"-"`
}

// Root is one native Agent home directory to scan.
type Root struct {
	Agent string
	Home  string
}

// CodeIntegration describes a completed automatic attempt, not current Git health.
type CodeIntegration struct {
	Status    string    `json:"status"`
	Message   string    `json:"message"`
	Before    string    `json:"before,omitempty"`
	Target    string    `json:"target"`
	Result    string    `json:"result,omitempty"`
	Conflicts []string  `json:"conflicts,omitempty"`
	At        time.Time `json:"at"`
}

// WorkspaceSupplement is one worktree asset the code environment cannot store.
// The bytes live in the Hub content store, never in a Git commit, so a large
// untracked file never has to fit a Git host's size limit. Path is relative to
// the worktree root and always slash-separated.
type WorkspaceSupplement struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Mode carries the executable bit only. A supplement is never a directory,
	// a symbolic link or a special file.
	Mode uint32 `json:"mode,omitempty"`
}

// WorkspaceCheckpoint describes the immutable code tree bound to a native manifest.
type WorkspaceCheckpoint struct {
	RemoteURL     string   `json:"remoteUrl,omitempty"`
	IdentityURL   string   `json:"identityUrl,omitempty"`
	CodeBytes     int64    `json:"codeBytes"`
	Redactions    int      `json:"redactions,omitempty"`
	SourceLineage string   `json:"sourceLineage"`
	RepoKey       string   `json:"repoKey"`
	Commit        string   `json:"commit"`
	Remote        string   `json:"remote"`
	Subdir        string   `json:"subdir,omitempty"`
	Included      []string `json:"included,omitempty"`
	Excluded      []string `json:"excluded,omitempty"`
	// LFSUsed records that the published snapshot carries Git LFS pointers, so
	// a restore must fetch the LFS objects before it checks the tree out.
	LFSUsed bool `json:"lfsUsed,omitempty"`
	// Supplements are explicitly declared worktree assets stored in the Hub
	// content store instead of the Git remote. They are never part of the commit.
	Supplements []WorkspaceSupplement `json:"supplements,omitempty"`
}

// RepoWorkspace is one device's observation of a session working directory.
type RepoWorkspace struct {
	DeviceID     string    `json:"deviceId"`
	DeviceName   string    `json:"deviceName"`
	Online       bool      `json:"online"`
	CWD          string    `json:"cwd"`
	Project      string    `json:"project"`
	RepoKey      string    `json:"repoKey"`
	RepoName     string    `json:"repoName"`
	LocalOnly    bool      `json:"localOnly"`
	WorktreeRoot string    `json:"worktreeRoot"`
	CommonDir    string    `json:"commonDir"`
	RemoteURL    string    `json:"remoteUrl"`
	HeadSHA      string    `json:"headSha"`
	TreeSHA      string    `json:"treeSha,omitempty"`
	Clean        bool      `json:"clean"`
	StatusKnown  bool      `json:"statusKnown"`
	IsGit        bool      `json:"isGit"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

type RepositorySummary struct {
	RepoKey      string          `json:"repoKey"`
	Name         string          `json:"name"`
	LocalOnly    bool            `json:"localOnly"`
	SessionCount int             `json:"sessionCount"`
	Workspaces   []RepoWorkspace `json:"workspaces"`
}

// Annotation is the user-managed state of one session.
type Annotation struct {
	Title    string `json:"title"`
	Favorite bool   `json:"favorite"`
	Hidden   bool   `json:"hidden"`
}

// ApplyTo overlays stored attributes; a blank stored title never replaces the
// native title.
func (a Annotation) ApplyTo(s Session) Session {
	if a.Title != "" {
		s.Title = a.Title
	}
	s.Favorite = a.Favorite
	s.Hidden = a.Hidden
	return s
}

// WarningKind is the stable category of a non-fatal native-data problem.
type WarningKind string

const (
	Corrupt          WarningKind = "corrupt"
	Truncated        WarningKind = "truncated"
	Unsupported      WarningKind = "unsupported"
	Oversized        WarningKind = "oversized"
	InvalidID        WarningKind = "invalid_id"
	UnsupportedAgent WarningKind = "unsupported_agent"
)

// Warning is one non-fatal problem discovered in native data.
type Warning struct {
	Kind    WarningKind
	Detail  string
	Subject string
	Limit   string
}

func (w Warning) String() string { return w.Detail }

type WarningDetail struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// BlockKind classifies one decoded block for structured rendering.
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

type DiffFileSummary struct {
	Path      string `json:"path"`
	Additions int    `json:"additions,omitempty"`
	Deletions int    `json:"deletions,omitempty"`
	Preview   string `json:"preview,omitempty"`
}

type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

type QuestionItem struct {
	Header  string   `json:"header,omitempty"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options,omitempty"`
}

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

// Message is one displayable turn decoded from a native record.
type Message struct {
	Role string          `json:"role"`
	Text string          `json:"text"`
	Time string          `json:"time,omitempty"`
	Meta *StructuredMeta `json:"meta,omitempty"`
}

// History is one page of a native conversation, decoded for the web API.
type History struct {
	Messages       []Message       `json:"messages"`
	Before         int64           `json:"before"`
	HasMore        bool            `json:"hasMore"`
	Warnings       []string        `json:"warnings"`
	WarningDetails []WarningDetail `json:"warningDetails"`
	SyncState      *SyncState      `json:"syncState,omitempty"`
	SyncBoundary   *SyncBoundary   `json:"syncBoundary,omitempty"`
}

// SyncedMessage is one decoded record uploaded from a native transcript.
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
type HistoryCursor struct {
	Offset        int64  `json:"offset"`
	FileHeadHash  string `json:"fileHeadHash,omitempty"`
	SyncedRecords int64  `json:"syncedRecords,omitempty"`
}

// UnmarshalJSON accepts the pre-file-head wire form (a bare offset).
func (c *HistoryCursor) UnmarshalJSON(data []byte) error {
	var offset int64
	if err := json.Unmarshal(data, &offset); err == nil {
		*c = HistoryCursor{Offset: offset}
		return nil
	}
	type cursor HistoryCursor
	var decoded cursor
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*c = HistoryCursor(decoded)
	return nil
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

type SyncState = SyncBoundary

// HubEvent carries durable history events (Seq>0) or transient invalidations.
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

const (
	MaxHistoryBatchMessages = 200
	MaxHistoryBodyBytes     = 512 << 10
	MaxHistoryBatchBytes    = MaxHistoryBodyBytes
	MaxHistoryWarningCount  = 200
	MaxHistoryWarningBytes  = 64 << 10
)
