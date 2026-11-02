package sessions

import "time"

// RepoWorkspace is one device's observation of a session working directory.
// StatusKnown distinguishes a failed Git probe from a dirty working tree.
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
