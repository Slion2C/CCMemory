package devices

import (
	"time"

	"agentrepo/internal/sessions"
)

// Device is one paired runner. Token hashes never appear on this type: the
// repository stores only sha256(token), and the raw device token is returned
// once at pairing time.
type Device struct {
	ID           string             `json:"id"`
	Name         string             `json:"name"`
	Role         string             `json:"role,omitempty"`
	Status       string             `json:"status"`
	RuntimeID    string             `json:"runtimeId,omitempty"`
	OS           string             `json:"os,omitempty"`
	Arch         string             `json:"arch,omitempty"`
	Hostname     string             `json:"hostname,omitempty"`
	Capabilities DeviceCapabilities `json:"capabilities"`
	LastSeenAt   *time.Time         `json:"lastSeenAt,omitempty"`
	RevokedAt    *time.Time         `json:"revokedAt,omitempty"`
	CreatedAt    time.Time          `json:"createdAt"`
	// AllowedRepos is the pairing code's repository scope: ["*"] or a list of
	// session project values.
	AllowedRepos []string `json:"allowedRepos"`
	// Online is derived from the live control connection, not from SQLite.
	Online bool `json:"online"`
}

// DeviceCapabilities is the Agent executable and version summary a runner
// reports. It must never carry credential file contents.
type DeviceCapabilities struct {
	WorkspaceIntegration bool              `json:"workspaceIntegration"`
	Agents               []AgentCapability `json:"agents"`
	// TerminalDemand reports that this Runner gates terminal output on browser
	// subscription. A Hub that sees it sends demand frames instead of buffering
	// output nobody is watching.
	TerminalDemand bool `json:"terminalDemand,omitempty"`
}

// AgentCapability is one local Agent CLI probe.
type AgentCapability struct {
	Name      string `json:"name"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	Available bool   `json:"available"`
}

// PairingToken is a one-time code. Token is set only in the response that
// creates it; the database keeps the hash.
type PairingToken struct {
	Token        string    `json:"token,omitempty"`
	DeviceName   string    `json:"deviceName"`
	AllowedRepos []string  `json:"allowedRepos"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

type PairInput struct {
	Token        string             `json:"token"`
	DeviceID     string             `json:"deviceId"`
	RuntimeID    string             `json:"runtimeId"`
	Name         string             `json:"name"`
	OS           string             `json:"os"`
	Arch         string             `json:"arch"`
	Hostname     string             `json:"hostname"`
	Capabilities DeviceCapabilities `json:"capabilities"`
}

// PromptAttachment asks a Runner to materialize one uploaded prompt image in
// the active session workspace. The Hub is the only sender.
type PromptAttachment struct {
	RequestID     string `json:"requestId"`
	SessionKey    string `json:"sessionKey"`
	RunID         string `json:"runId"`
	WorkspacePath string `json:"workspacePath"`
	SHA256        string `json:"sha256"`
	Name          string `json:"name"`
	Path          string `json:"path,omitempty"`
	Error         string `json:"error,omitempty"`
}

// DirectoryEntry is one subdirectory returned by a Runner directory browse.
type DirectoryEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsGit bool   `json:"isGit,omitempty"`
}

// BrowseDirectory requests or returns one read-only directory listing from a
// Runner. Only subdirectories are returned; file contents are never read.
type BrowseDirectory struct {
	RequestID string           `json:"requestId"`
	Path      string           `json:"path,omitempty"`
	Parent    string           `json:"parent,omitempty"`
	Roots     []string         `json:"roots,omitempty"`
	Entries   []DirectoryEntry `json:"entries,omitempty"`
	Error     string           `json:"error,omitempty"`
}

// WorkspaceInit asks one Runner to preview or initialize a Git repository in a
// workspace directory. Preview lists what the initial commit would include; it
// never reads file contents. Execute creates .git and the initial commit with
// the same built-in exclusions a directory snapshot applies.
type WorkspaceInit struct {
	RequestID      string   `json:"requestId"`
	Path           string   `json:"path,omitempty"`
	Mode           string   `json:"mode,omitempty"` // preview | execute
	Branch         string   `json:"branch,omitempty"`
	WriteGitignore bool     `json:"writeGitignore,omitempty"`
	Name           string   `json:"name,omitempty"`
	Email          string   `json:"email,omitempty"`
	Exists         bool     `json:"exists,omitempty"`
	RepoRoot       string   `json:"repoRoot,omitempty"`
	Files          int      `json:"files,omitempty"`
	TotalBytes     int64    `json:"totalBytes,omitempty"`
	Excluded       []string `json:"excluded,omitempty"`
	Commit         string   `json:"commit,omitempty"`
	BranchResult   string   `json:"branchResult,omitempty"`
	Error          string   `json:"error,omitempty"`
}

// WorkspaceDelete asks one Runner to remove a registered workspace directory.
// The Hub only sends paths the operator explicitly confirmed; the Runner still
// refuses volume roots, the user home and its own data directory.
type WorkspaceDelete struct {
	RequestID string `json:"requestId"`
	Path      string `json:"path,omitempty"`
	Removed   bool   `json:"removed,omitempty"`
	Error     string `json:"error,omitempty"`
}

type Presence struct {
	WorkspaceInit    *WorkspaceInit                    `json:"workspaceInit,omitempty"`
	WorkspaceDelete  *WorkspaceDelete                  `json:"workspaceDelete,omitempty"`
	BrowseDirectory  *BrowseDirectory                  `json:"browseDirectory,omitempty"`
	PromptAttachment *PromptAttachment                 `json:"promptAttachment,omitempty"`
	RunClaim         *sessions.RunClaim                `json:"runClaim,omitempty"`
	Workspaces       []sessions.RepoWorkspace          `json:"workspaces,omitempty"`
	Sessions         []sessions.Session                `json:"sessions,omitempty"`
	Type             string                            `json:"type"`
	ScanRequested    bool                              `json:"scanRequested,omitempty"`
	DeviceID         string                            `json:"deviceId,omitempty"`
	RuntimeID        string                            `json:"runtimeId,omitempty"`
	OS               string                            `json:"os,omitempty"`
	Arch             string                            `json:"arch,omitempty"`
	Hostname         string                            `json:"hostname,omitempty"`
	Capabilities     DeviceCapabilities                `json:"capabilities"`
	SessionKey       string                            `json:"sessionKey,omitempty"`
	RepoKey          string                            `json:"repoKey,omitempty"`
	FileHeadHash     string                            `json:"fileHeadHash,omitempty"`
	StartOffset      int64                             `json:"startOffset,omitempty"`
	EndOffset        int64                             `json:"endOffset,omitempty"`
	SyncedRecords    int64                             `json:"syncedRecords,omitempty"`
	Reset            bool                              `json:"reset,omitempty"`
	Messages         []sessions.SyncedMessage          `json:"messages,omitempty"`
	Warnings         []sessions.WarningDetail          `json:"warnings,omitempty"`
	Error            string                            `json:"error,omitempty"`
	CommittedOffset  int64                             `json:"committedOffset,omitempty"`
	EventSeq         int64                             `json:"eventSeq,omitempty"`
	HistoryCursors   map[string]sessions.HistoryCursor `json:"historyCursors,omitempty"`
}
