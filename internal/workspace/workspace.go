// Package workspace owns the Project and workspace catalog value types plus the
// pure rules that derive stable identities. Lineage still owns the protocol
// transaction and persists the catalog through its own port.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"time"
)

type Project struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	RepoKeys     []string          `json:"repoKeys"`
	Defaults     map[string]string `json:"defaults"`
	DefaultReady map[string]bool   `json:"defaultReady,omitempty"`
}

type ProjectWorkspace struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"projectId"`
	DeviceID   string    `json:"deviceId"`
	Path       string    `json:"path"`
	CommonDir  string    `json:"commonDir,omitempty"`
	Kind       string    `json:"kind"`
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

func PathKey(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	if len(path) > 1 && path[1] == ':' || strings.HasPrefix(path, "//") {
		path = strings.ToLower(path)
	}
	return strings.TrimRight(path, "/")
}

// RegisterWorkspace returns the existing catalog entry for the same device and
// path, or adds one and makes it the project default when none is set.
func RegisterWorkspace(c *WorkspaceCatalog, p Project, device, path string, now time.Time) ProjectWorkspace {
	for _, w := range c.Workspaces {
		if w.DeviceID == device && PathKey(w.Path) == PathKey(path) {
			return w
		}
	}
	w := ProjectWorkspace{ID: StableID("workspace-", device+"\x00"+PathKey(path)), ProjectID: p.ID, DeviceID: device, Path: path, Kind: "repository", Status: "pending", CreatedAt: now}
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
