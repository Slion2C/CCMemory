// Package workspace owns the Project and workspace catalog value types plus the
// pure rules that derive stable identities. Lineage still owns the protocol
// transaction and persists the catalog through its own port.
package workspace

import (
	"agentrepo/internal/platform/pathidentity"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"time"
)

type Project struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	RepoKeys     []string          `json:"repoKeys"`
	Defaults     map[string]string `json:"defaults"`
	DefaultReady map[string]bool   `json:"defaultReady,omitempty"`
	// Origin is "explicit" for a project the operator created directly and
	// empty (discovered) for a project derived from a session or workspace.
	// Explicit projects survive even when they have no sessions or workspaces.
	Origin    string    `json:"origin,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

type ProjectWorkspace struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	DeviceID  string `json:"deviceId"`
	Path      string `json:"path"`
	CommonDir string `json:"commonDir,omitempty"`
	Kind      string `json:"kind"`
	// RepoKey is the repository identity the Runner probed for this directory.
	// It can change after a plain directory is initialized as a Git repository;
	// the Hub adds it to the project's aliases instead of rejecting the report.
	RepoKey string `json:"repoKey,omitempty"`
	// Managed is true for AgentRepo-managed workspaces under the Runner data
	// directory. Their directory snapshots are automatic; user directories
	// require explicit consent.
	Managed bool `json:"managed,omitempty"`
	// Empty and Files are the bounded content probe for non-Git directories.
	// Files stops at 1000 so a huge directory never stalls the workspace report.
	Empty      bool      `json:"empty,omitempty"`
	Files      int       `json:"files,omitempty"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	Head       string    `json:"head,omitempty"`
	Dirty      bool      `json:"dirty"`
	ObservedAt time.Time `json:"observedAt"`
	CreatedAt  time.Time `json:"createdAt"`
}

type WorkspaceCatalog struct {
	Projects   map[string]Project          `json:"projects"`
	Workspaces map[string]ProjectWorkspace `json:"workspaces"`
}

func StableID(prefix, value string) string {
	sum := sha256.Sum256([]byte(value))
	return prefix + hex.EncodeToString(sum[:16])
}

// PathKey keeps the historical name; the rule lives in platform/pathidentity.
func PathKey(path string) string { return pathidentity.Workspace(path) }

func RegisterWorkspace(c *WorkspaceCatalog, p Project, device, path string, now time.Time) ProjectWorkspace {
	for _, w := range c.Workspaces {
		if w.DeviceID == device && pathidentity.Workspace(w.Path) == pathidentity.Workspace(path) {
			return w
		}
	}
	w := ProjectWorkspace{ID: StableID("workspace-", device+"\x00"+pathidentity.Workspace(path)), ProjectID: p.ID, DeviceID: device, Path: path, Kind: "repository", Status: "pending", CreatedAt: now}
	c.Workspaces[w.ID] = w
	if p.Defaults == nil {
		p.Defaults = map[string]string{}
	}
	if p.Defaults[device] == "" {
		p.Defaults[device] = w.ID
	}
	c.Projects[p.ID] = p
	return w
}

// CleanPath is a convenience for callers that need the normalized form.
func CleanPath(path string) string { return filepath.Clean(path) }
