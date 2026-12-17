package lineage

import (
	"context"
	"sort"
	"strings"

	"agentrepo/internal/sessions"
)

const projectNameLimit = 120

// ProjectDeleteOptions controls what happens to a project's dependants.
// The project row itself is always removed.
type ProjectDeleteOptions struct {
	DeleteSessions       bool
	TargetProjectID      string
	DeleteWorkspaceFiles bool
}

// ProjectDeleteResult reports what the catalog transaction removed. Workspace
// file deletion is performed by the transport layer, which owns Runner
// connections, and is reported separately.
type ProjectDeleteResult struct {
	ProjectID  string             `json:"projectId"`
	Sessions   []string           `json:"sessions,omitempty"`
	Workspaces []ProjectWorkspace `json:"workspaces,omitempty"`
	MovedTo    string             `json:"movedTo,omitempty"`
}

// CreateProject creates an explicit project. A workspace path is optional and
// registers the first directory on that Runner; an already registered
// directory returns its existing project instead of creating a duplicate.
func (s *Service) CreateProject(ctx context.Context, caller Caller, name, deviceID, path string) (Project, error) {
	if !caller.Admin {
		return Project{}, ErrForbidden
	}
	name = strings.TrimSpace(name)
	if len(name) > projectNameLimit || strings.ContainsAny(name, "\x00\r\n") {
		return Project{}, ErrConflict
	}
	if (deviceID == "") != (path == "") {
		return Project{}, ErrConflict
	}
	if path != "" && (len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n")) {
		return Project{}, ErrConflict
	}
	var out Project
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		c, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		now := s.now().UTC()
		if path != "" {
			if w, ok := workspaceByPath(c, deviceID, path); ok {
				p, ok := c.Projects[w.ProjectID]
				if !ok {
					return ErrConflict
				}
				out = p
				return nil
			}
			if name == "" {
				name = sessions.LocalRepoName(path)
			}
			out = Project{
				ID: stableID("project-", "explicit:"+newID()), Name: name,
				RepoKeys: []string{sessions.LocalRepoKey(deviceID, path)},
				Defaults: map[string]string{}, Origin: "explicit",
				CreatedAt: now, UpdatedAt: now,
			}
			c.Projects[out.ID] = out
			w := registerWorkspace(&c, out, deviceID, path, now)
			if w.ProjectID != out.ID {
				return ErrConflict
			}
			out = c.Projects[out.ID]
			return tx.PutWorkspaceCatalog(c)
		}
		if name == "" {
			name = "新项目"
		}
		out = Project{
			ID: stableID("project-", "explicit:"+newID()), Name: name,
			RepoKeys: []string{}, Defaults: map[string]string{}, Origin: "explicit",
			CreatedAt: now, UpdatedAt: now,
		}
		c.Projects[out.ID] = out
		return tx.PutWorkspaceCatalog(c)
	})
	return out, err
}

func (s *Service) RenameProject(ctx context.Context, caller Caller, id, name string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > projectNameLimit || strings.ContainsAny(name, "\x00\r\n") {
		return ErrConflict
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		c, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		p, ok := c.Projects[id]
		if !ok || !projectVisible(caller, p) {
			return ErrMissing
		}
		p.Name = name
		p.UpdatedAt = s.now().UTC()
		c.Projects[id] = p
		return tx.PutWorkspaceCatalog(c)
	})
}

// DeleteProject removes the project. Sessions are either deleted or moved to
// another existing project; workspace rows are always removed. The filesystem
// is never touched here, even when DeleteWorkspaceFiles is set; the transport
// sends those deletions to the owning Runners.
func (s *Service) DeleteProject(ctx context.Context, caller Caller, id string, opts ProjectDeleteOptions) (ProjectDeleteResult, error) {
	var out ProjectDeleteResult
	if !caller.Admin {
		return out, ErrForbidden
	}
	out.ProjectID = id
	var summaryDigests []string
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		c, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		p, ok := c.Projects[id]
		if !ok || !projectVisible(caller, p) {
			return ErrMissing
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		owned := make([]ProjectWorkspace, 0)
		for _, w := range c.Workspaces {
			if w.ProjectID == id {
				owned = append(owned, w)
			}
		}
		sort.Slice(owned, func(i, j int) bool {
			if owned[i].DeviceID != owned[j].DeviceID {
				return owned[i].DeviceID < owned[j].DeviceID
			}
			return owned[i].Path < owned[j].Path
		})
		var projectStates []State
		for _, st := range states {
			if st.ProjectID == id {
				projectStates = append(projectStates, st)
			}
		}
		for _, st := range projectStates {
			if live(st) || st.Reservation != nil || st.Lease != nil {
				return ErrProjectBusy
			}
			for _, run := range st.Runs {
				if run.State == "pending" || run.State == "stop_unknown" || (run.Worktree != nil && run.Worktree.Status != "removed") {
					return ErrProjectBusy
				}
			}
		}
		target := ""
		if !opts.DeleteSessions && len(projectStates) > 0 {
			target = strings.TrimSpace(opts.TargetProjectID)
			if target == "" {
				return ErrProjectTargetRequired
			}
			if target == id || !projectVisible(caller, c.Projects[target]) {
				return ErrConflict
			}
			if _, ok := c.Projects[target]; !ok {
				return ErrConflict
			}
		}
		ownedIDs := make(map[string]bool, len(owned))
		for _, w := range owned {
			ownedIDs[w.ID] = true
		}
		if opts.DeleteSessions {
			all := make(map[string]bool, len(projectStates))
			for _, st := range projectStates {
				all[st.ID] = true
			}
			for _, other := range states {
				if other.Parent == nil || other.Parent.Kind == ParentKindHandoff || !all[other.Parent.LineageID] || all[other.ID] {
					continue
				}
				// A fork outside the deleted project would be orphaned.
				return ErrProjectBusy
			}
			for _, st := range projectStates {
				out.Sessions = append(out.Sessions, st.ID)
				if collector, ok := tx.(handoffSummaryCollector); ok {
					digests, err := collector.HandoffSummaryDigests(st.ID)
					if err != nil {
						return err
					}
					summaryDigests = append(summaryDigests, digests...)
				}
				if err := tx.DeleteState(st.ID); err != nil {
					return err
				}
			}
		} else if len(projectStates) > 0 {
			out.MovedTo = target
			for _, st := range projectStates {
				st.ProjectID = target
				for device, wid := range st.WorkspaceBindings {
					if ownedIDs[wid] {
						delete(st.WorkspaceBindings, device)
					}
				}
				for device, path := range st.DeviceWorkspaces {
					for _, w := range owned {
						if w.DeviceID == device && pathKey(w.Path) == pathKey(path) {
							delete(st.DeviceWorkspaces, device)
							break
						}
					}
				}
				if err := tx.PutState(st); err != nil {
					return err
				}
			}
		}
		for _, w := range owned {
			delete(c.Workspaces, w.ID)
			if p.Defaults[w.DeviceID] == w.ID {
				delete(p.Defaults, w.DeviceID)
			}
		}
		delete(c.Projects, id)
		out.Workspaces = owned
		if err := tx.PutWorkspaceCatalog(c); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if s.summaryCleanup != nil && len(summaryDigests) > 0 {
		if err := s.summaryCleanup(ctx, summaryDigests); err != nil {
			return out, err
		}
	}
	return out, nil
}
