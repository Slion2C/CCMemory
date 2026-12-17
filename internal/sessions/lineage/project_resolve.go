package lineage

import (
	"errors"
	"time"

	"agentrepo/internal/sessions"
)

var (
	// ErrWorkspaceRequired rejects a start that does not name the workspace the
	// operator explicitly selected. There is no implicit auto workspace.
	ErrWorkspaceRequired = errors.New("workspace_required")
	// ErrProjectBusy rejects deleting or restructuring a project while one of
	// its sessions still has a live run, reservation or lease.
	ErrProjectBusy = errors.New("project_has_active_sessions")
	// ErrProjectTargetRequired asks the caller to name where kept sessions move
	// when their project is deleted.
	ErrProjectTargetRequired = errors.New("project_target_required")
)

// resolveStartWorkspace returns the catalog workspace for an explicit start
// selection. A manual path without a project gets a discovered project derived
// from that directory, so a session can always be started on a fresh path.
func resolveStartWorkspace(c *WorkspaceCatalog, device, workspaceID, path, preferredProjectID string, now time.Time) (ProjectWorkspace, Project, error) {
	if workspaceID != "" {
		w, ok := c.Workspaces[workspaceID]
		if !ok || w.DeviceID != device {
			return ProjectWorkspace{}, Project{}, ErrConflict
		}
		p, ok := c.Projects[w.ProjectID]
		if !ok {
			return ProjectWorkspace{}, Project{}, ErrConflict
		}
		return w, p, nil
	}
	if path == "" {
		return ProjectWorkspace{}, Project{}, ErrWorkspaceRequired
	}
	if w, ok := workspaceByPath(*c, device, path); ok {
		p, ok := c.Projects[w.ProjectID]
		if !ok {
			return ProjectWorkspace{}, Project{}, ErrConflict
		}
		return w, p, nil
	}
	key := sessions.LocalRepoKey(device, path)
	if p, ok := findProjectByRepoKey(*c, key); ok {
		w := registerWorkspace(c, p, device, path, now)
		if w.ProjectID != p.ID {
			return ProjectWorkspace{}, Project{}, ErrConflict
		}
		return w, p, nil
	}
	// A session created inside a project keeps that project when the operator
	// types a new directory for it; the directory becomes that project's
	// workspace instead of spawning a second project.
	if preferredProjectID != "" {
		if p, ok := c.Projects[preferredProjectID]; ok {
			w := registerWorkspace(c, p, device, path, now)
			if w.ProjectID != p.ID {
				return ProjectWorkspace{}, Project{}, ErrConflict
			}
			if p.Defaults == nil {
				p.Defaults = map[string]string{}
			}
			if p.Defaults[device] == "" {
				p.Defaults[device] = w.ID
			}
			c.Projects[p.ID] = p
			return w, p, nil
		}
	}
	p := Project{
		ID: stableID("project-", key), Name: sessions.LocalRepoName(path),
		RepoKeys: []string{key}, Defaults: map[string]string{},
		Origin: "discovered", CreatedAt: now, UpdatedAt: now,
	}
	c.Projects[p.ID] = p
	w := registerWorkspace(c, p, device, path, now)
	if w.ProjectID != p.ID {
		return ProjectWorkspace{}, Project{}, ErrConflict
	}
	return w, p, nil
}

// ensureProjectWorkspace registers a path under an existing project (used when
// resuming a worktree created by a prior run).
func ensureProjectWorkspace(c *WorkspaceCatalog, projectID, device, path string, now time.Time) (ProjectWorkspace, Project, error) {
	p, ok := c.Projects[projectID]
	if !ok {
		return ProjectWorkspace{}, Project{}, ErrConflict
	}
	w := registerWorkspace(c, p, device, path, now)
	if w.ProjectID != p.ID {
		return ProjectWorkspace{}, Project{}, ErrConflict
	}
	return w, p, nil
}
