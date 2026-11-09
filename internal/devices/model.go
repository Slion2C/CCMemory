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
	Token        string
	DeviceID     string
	RuntimeID    string
	Name         string
	OS           string
	Arch         string
	Hostname     string
	Capabilities DeviceCapabilities
}

type Presence struct {
	RunClaim        *sessions.RunClaim
	Workspaces      []sessions.RepoWorkspace
	Sessions        []sessions.Session
	Type            string
	ScanRequested   bool
	DeviceID        string
	RuntimeID       string
	OS              string
	Arch            string
	Hostname        string
	Capabilities    DeviceCapabilities
	SessionKey      string
	RepoKey         string
	FileHeadHash    string
	StartOffset     int64
	EndOffset       int64
	SyncedRecords   int64
	Reset           bool
	Messages        []sessions.SyncedMessage
	Warnings        []sessions.WarningDetail
	Error           string
	CommittedOffset int64
	EventSeq        int64
	HistoryCursors  map[string]sessions.HistoryCursor
}
