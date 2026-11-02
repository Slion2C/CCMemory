package model

import (
	"encoding/json"
	"time"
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
	Agents []AgentCapability `json:"agents"`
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

// AuthPrincipal is the browser session or scoped access token currently
// acting on a request. AllowedRepos matches repoKey, repoName or the original
// sessions.project value; ["*"] grants the whole directory.
type AuthPrincipal struct {
	ID            string   `json:"-"`
	Label         string   `json:"label,omitempty"`
	Admin         bool     `json:"admin"`
	AllowedRepos  []string `json:"allowedRepos"`
	Authenticated bool     `json:"authenticated"`
	// DeviceID is set only for a runner device token. Browser sessions leave
	// it empty.
	DeviceID string `json:"-"`
}

// PairRequest is the body a runner sends to redeem a pairing code.
type PairRequest struct {
	Token        string             `json:"token"`
	DeviceID     string             `json:"deviceId"`
	RuntimeID    string             `json:"runtimeId"`
	Name         string             `json:"name"`
	OS           string             `json:"os"`
	Arch         string             `json:"arch"`
	Hostname     string             `json:"hostname"`
	Capabilities DeviceCapabilities `json:"capabilities"`
}

// RunnerFrame is one control-channel message. workspaces carries a complete
// device snapshot; hello, heartbeat and capabilities omit those fields.
type RunnerFrame struct {
	Workspaces   []RepoWorkspace    `json:"workspaces,omitempty"`
	Sessions     []Session          `json:"sessions,omitempty"`
	Type         string             `json:"type"`
	DeviceID     string             `json:"deviceId,omitempty"`
	RuntimeID    string             `json:"runtimeId,omitempty"`
	OS           string             `json:"os,omitempty"`
	Arch         string             `json:"arch,omitempty"`
	Hostname     string             `json:"hostname,omitempty"`
	Capabilities DeviceCapabilities `json:"capabilities"`
	// History batch fields are populated only for Type == "history_batch".
	// RepoKey is retained for wire compatibility but is never an authorization
	// source; the Hub resolves the persisted session row by device and key.
	SessionKey      string                   `json:"sessionKey,omitempty"`
	RepoKey         string                   `json:"repoKey,omitempty"`
	FileHeadHash    string                   `json:"fileHeadHash,omitempty"`
	StartOffset     int64                    `json:"startOffset,omitempty"`
	EndOffset       int64                    `json:"endOffset,omitempty"`
	SyncedRecords   int64                    `json:"syncedRecords,omitempty"`
	Reset           bool                     `json:"reset,omitempty"`
	Messages        []SyncedMessage          `json:"messages,omitempty"`
	Warnings        []WarningDetail          `json:"warnings,omitempty"`
	Error           string                   `json:"error,omitempty"`
	CommittedOffset int64                    `json:"committedOffset,omitempty"`
	EventSeq        int64                    `json:"eventSeq,omitempty"`
	HistoryCursors  map[string]HistoryCursor `json:"historyCursors,omitempty"`
}

// HistoryCursor is the Hub's durable resume point for one native transcript.
// The file head is part of the cursor because a byte offset is meaningful only
// for the exact file version from which it was read.
type HistoryCursor struct {
	Offset        int64  `json:"offset"`
	FileHeadHash  string `json:"fileHeadHash,omitempty"`
	SyncedRecords int64  `json:"syncedRecords,omitempty"`
}

// UnmarshalJSON accepts the pre-file-head wire form (a bare offset) so a
// runner can reconnect to an older Hub while newer Hubs send the full cursor.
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
