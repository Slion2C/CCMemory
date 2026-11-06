package sessions

import "time"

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

// RepoWorkspace is one device's observation of a session working directory.
// StatusKnown distinguishes a failed Git probe from a dirty working tree.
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
}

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
