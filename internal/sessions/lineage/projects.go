package lineage

import (
	"agentrepo/internal/sessions"
	"agentrepo/internal/workspace"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

type Project = workspace.Project
type ProjectWorkspace = workspace.ProjectWorkspace
type WorkspaceCatalog = workspace.WorkspaceCatalog

var stableID = workspace.StableID
var pathKey = workspace.PathKey
var registerWorkspace = workspace.RegisterWorkspace

func includes(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func placeholderRepoKey(key string) bool {
	return strings.HasPrefix(key, "local:hub:")
}

// placeholderProject is a legacy catalog row created only to group one
// Hub-created session. It is not a real project: the session becomes
// unassigned until it is started in an explicitly chosen workspace.
func placeholderProject(p Project) bool {
	if len(p.RepoKeys) == 0 {
		return false
	}
	for _, key := range p.RepoKeys {
		if !placeholderRepoKey(key) {
			return false
		}
	}
	return true
}

func catalogProject(c WorkspaceCatalog, st State) (Project, bool) {
	if p, ok := c.Projects[st.ProjectID]; ok {
		if placeholderProject(p) {
			return Project{}, false
		}
		return p, true
	}
	if placeholderRepoKey(st.RepoKey) {
		return Project{}, false
	}
	keys := []string{st.RepoKey}
	for _, cp := range st.Checkpoints {
		if cp.Workspace != nil && cp.Workspace.RepoKey != "" && !placeholderRepoKey(cp.Workspace.RepoKey) {
			keys = append(keys, cp.Workspace.RepoKey)
		}
	}
	// Stable ordering avoids map iteration affecting identity migration.
	ids := make([]string, 0, len(c.Projects))
	for id := range c.Projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := c.Projects[id]
		for _, key := range keys {
			if includes(p.RepoKeys, key) {
				return p, true
			}
		}
	}
	name := sessions.LocalRepoName(st.RepoKey)
	for _, key := range keys {
		if strings.HasPrefix(key, "git:") {
			name = sessions.LocalRepoName(strings.TrimPrefix(key, "git:"))
			break
		}
	}
	return Project{ID: stableID("project-", st.RepoKey), Name: name, RepoKeys: keys, Defaults: map[string]string{}, Origin: "discovered"}, true
}

func findProjectByRepoKey(c WorkspaceCatalog, key string) (Project, bool) {
	ids := make([]string, 0, len(c.Projects))
	for id := range c.Projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := c.Projects[id]
		if includes(p.RepoKeys, key) {
			return p, true
		}
	}
	return Project{}, false
}

func workspaceByPath(c WorkspaceCatalog, device, path string) (ProjectWorkspace, bool) {
	ids := make([]string, 0, len(c.Workspaces))
	for id := range c.Workspaces {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		w := c.Workspaces[id]
		if w.DeviceID == device && pathKey(w.Path) == pathKey(path) {
			return w, true
		}
	}
	return ProjectWorkspace{}, false
}

// migratePlaceholderSession moves a session that actually ran in a workspace
// out of the legacy placeholder project and into a project derived from that
// directory. Never-started sessions stay unassigned.
func migratePlaceholderSession(c *WorkspaceCatalog, st *State, now time.Time) (Project, bool) {
	if len(st.Runs) == 0 {
		return Project{}, false
	}
	ids := make([]string, 0, len(st.Runs))
	for id := range st.Runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var device, path string
	for i := len(ids) - 1; i >= 0; i-- {
		run := st.Runs[ids[i]]
		if run.WorkspacePath != "" && run.Runtime.DeviceID != "" {
			device, path = run.Runtime.DeviceID, run.WorkspacePath
			break
		}
	}
	if path == "" {
		devices := make([]string, 0, len(st.DeviceWorkspaces))
		for d := range st.DeviceWorkspaces {
			devices = append(devices, d)
		}
		sort.Strings(devices)
		for _, d := range devices {
			if st.DeviceWorkspaces[d] != "" {
				device, path = d, st.DeviceWorkspaces[d]
				break
			}
		}
	}
	if device == "" || path == "" {
		return Project{}, false
	}
	key := sessions.LocalRepoKey(device, path)
	p, ok := findProjectByRepoKey(*c, key)
	if !ok {
		name := strings.TrimSpace(st.Title)
		if name == "" {
			name = sessions.LocalRepoName(path)
		}
		p = Project{
			ID: stableID("project-", key), Name: name, RepoKeys: []string{key},
			Defaults: map[string]string{}, Origin: "discovered", CreatedAt: now, UpdatedAt: now,
		}
		c.Projects[p.ID] = p
	}
	if w, exists := workspaceByPath(*c, device, path); exists {
		if legacy, ok := c.Projects[w.ProjectID]; ok && placeholderProject(legacy) {
			w.ProjectID = p.ID
			c.Workspaces[w.ID] = w
		}
		if p.Defaults == nil {
			p.Defaults = map[string]string{}
		}
		if p.Defaults[device] == "" {
			p.Defaults[device] = w.ID
		}
		c.Projects[p.ID] = p
		if st.WorkspaceBindings == nil {
			st.WorkspaceBindings = map[string]string{}
		}
		st.WorkspaceBindings[device] = w.ID
	} else if w := registerWorkspace(c, p, device, path, now); w.ProjectID == p.ID {
		if st.WorkspaceBindings == nil {
			st.WorkspaceBindings = map[string]string{}
		}
		st.WorkspaceBindings[device] = w.ID
	}
	if st.DeviceWorkspaces == nil {
		st.DeviceWorkspaces = map[string]string{}
	}
	st.DeviceWorkspaces[device] = path
	st.ProjectID = p.ID
	return p, true
}

func clearPlaceholderBindings(c WorkspaceCatalog, st *State) {
	for device, id := range st.WorkspaceBindings {
		w, ok := c.Workspaces[id]
		if !ok {
			delete(st.WorkspaceBindings, device)
			continue
		}
		if p, ok := c.Projects[w.ProjectID]; !ok || placeholderProject(p) {
			delete(st.WorkspaceBindings, device)
		}
	}
}

func removePlaceholderCatalog(c *WorkspaceCatalog) {
	for id, p := range c.Projects {
		if placeholderProject(p) {
			delete(c.Projects, id)
		}
	}
	for id, w := range c.Workspaces {
		if _, ok := c.Projects[w.ProjectID]; !ok {
			delete(c.Workspaces, id)
		}
	}
}

// MigrateWorkspaceCatalog applies the idempotent project/workspace migration
// once at storage initialization. Historically every snapshot/session poll ran
// it, which scanned all lineages on the single writer connection on each tick.
// The write paths that create or bind sessions still call the same function
// inside their own transaction when they need the catalog.
func MigrateWorkspaceCatalog(ctx context.Context, store Store, now time.Time) error {
	return store.ProtocolTransaction(ctx, func(tx Transaction) error {
		_, err := migrateWorkspaceCatalog(tx, now)
		return err
	})
}

// migrateWorkspaceCatalog is idempotent. It does not move files or alter Git.
func migrateWorkspaceCatalog(tx Transaction, now time.Time) (WorkspaceCatalog, error) {
	c, err := tx.WorkspaceCatalog()
	if err != nil {
		return c, err
	}
	if c.Projects == nil {
		c.Projects = map[string]Project{}
	}
	if c.Workspaces == nil {
		c.Workspaces = map[string]ProjectWorkspace{}
	}
	// A read-only poll must not rewrite the catalog row when the migration has
	// nothing to add. Compare the stored bytes before and after.
	before, err := persistedCatalogKey(c)
	if err != nil {
		return c, err
	}
	states, err := tx.States()
	if err != nil {
		return c, err
	}
	rows, err := tx.Listening("")
	if err != nil {
		return c, err
	}
	sort.SliceStable(states, func(i, j int) bool {
		if (states[i].Parent == nil) != (states[j].Parent == nil) {
			return states[i].Parent == nil
		}
		return states[i].ID < states[j].ID
	})
	// The loop below only updates its copy of each state, so collect the
	// projects that a session keeps alive while the mapping is decided.
	referenced := make(map[string]bool, len(states))
	for i := range states {
		st := states[i]
		// The before/after encodings decide whether PutState is needed. A marshal
		// failure is a migration bug, not a reason to skip the write silently.
		original, err := json.Marshal(st)
		if err != nil {
			return c, err
		}
		var p Project
		hasProject := false
		if existing, ok := c.Projects[st.ProjectID]; ok && placeholderProject(existing) {
			// Legacy Hub-session placeholder: a started session moves to a
			// project derived from the workspace it actually used; an unstarted
			// session becomes unassigned until it is started explicitly.
			if migrated, ok := migratePlaceholderSession(&c, &st, now); ok {
				p, hasProject = migrated, true
			} else {
				st.ProjectID = ""
				clearPlaceholderBindings(c, &st)
			}
		} else {
			p, hasProject = catalogProject(c, st)
		}
		if !hasProject {
			clearPlaceholderBindings(c, &st)
			updated, err := json.Marshal(st)
			if err != nil {
				return c, err
			}
			if string(original) != string(updated) {
				if err = tx.PutState(st); err != nil {
					return c, err
				}
			}
			continue
		}
		if p.Defaults == nil {
			p.Defaults = map[string]string{}
		}
		if !placeholderRepoKey(st.RepoKey) && !includes(p.RepoKeys, st.RepoKey) {
			p.RepoKeys = append(p.RepoKeys, st.RepoKey)
		}
		for _, cp := range st.Checkpoints {
			if cp.Workspace == nil || cp.Workspace.RepoKey == "" || placeholderRepoKey(cp.Workspace.RepoKey) {
				continue
			}
			if !includes(p.RepoKeys, cp.Workspace.RepoKey) {
				p.RepoKeys = append(p.RepoKeys, cp.Workspace.RepoKey)
				if strings.HasPrefix(cp.Workspace.RepoKey, "git:") {
					p.Name = sessions.LocalRepoName(strings.TrimPrefix(cp.Workspace.RepoKey, "git:"))
				}
			}
		}
		c.Projects[p.ID] = p
		referenced[p.ID] = true
		st.ProjectID = p.ID
		if st.WorkspaceBindings == nil {
			st.WorkspaceBindings = map[string]string{}
		}
		devices := make([]string, 0, len(st.DeviceWorkspaces))
		for d := range st.DeviceWorkspaces {
			devices = append(devices, d)
		}
		sort.Strings(devices)
		for _, d := range devices {
			if _, ok := st.WorkspaceBindings[d]; !ok {
				w := registerWorkspace(&c, c.Projects[p.ID], d, st.DeviceWorkspaces[d], now)
				if w.ProjectID == p.ID {
					st.WorkspaceBindings[d] = w.ID
				}
			}
		}
		for _, row := range rows {
			if row.LineageID != st.ID || row.CWD == "" || !row.Present || !row.Selected {
				continue
			}
			if _, ok := st.WorkspaceBindings[row.DeviceID]; ok {
				continue
			}
			w := registerWorkspace(&c, c.Projects[p.ID], row.DeviceID, row.CWD, now)
			if w.ProjectID == p.ID {
				st.WorkspaceBindings[row.DeviceID] = w.ID
			}
			pp := c.Projects[p.ID]
			remote := false
			for _, key := range pp.RepoKeys {
				if strings.HasPrefix(key, "git:") {
					remote = true
				}
			}
			if !remote && st.Parent == nil {
				pp.Name = sessions.LocalRepoName(row.CWD)
				c.Projects[p.ID] = pp
			}
		}
		updated, err := json.Marshal(st)
		if err != nil {
			return c, err
		}
		if string(original) != string(updated) {
			if err = tx.PutState(st); err != nil {
				return c, err
			}
		}
	}
	removePlaceholderCatalog(&c)
	if err := coalesceProjects(tx, &c); err != nil {
		return c, err
	}
	// Historical catalogs accumulated one project per deleted Hub-created
	// session. A project that neither a session nor a registered workspace
	// references cannot be reached from the UI, so dropping it keeps the
	// catalog from growing without changing any live binding. Coalescing only
	// ever rewrites states towards a surviving project id, and every surviving
	// target was referenced before the merge, so this set stays conservative.
	pruneOrphanProjects(&c, referenced)
	after, err := persistedCatalogKey(c)
	if err != nil {
		return c, err
	}
	if after == before {
		return c, nil
	}
	return c, tx.PutWorkspaceCatalog(c)
}

// A project can learn its remote identity after its first local-only session.
// Join aliases without moving any workspace or changing session identity.
func coalesceProjects(tx Transaction, c *WorkspaceCatalog) error {
	ids := make([]string, 0, len(c.Projects))
	for id := range c.Projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	replacements := map[string]string{}
	for i, a := range ids {
		p, exists := c.Projects[a]
		if !exists {
			continue
		}
		for _, b := range ids[i+1:] {
			other, ok := c.Projects[b]
			if !ok {
				continue
			}
			shared := false
			for _, key := range other.RepoKeys {
				if key != "" && includes(p.RepoKeys, key) {
					shared = true
					break
				}
			}
			if !shared {
				continue
			}
			for _, key := range other.RepoKeys {
				if !includes(p.RepoKeys, key) {
					p.RepoKeys = append(p.RepoKeys, key)
				}
			}
			for d, id := range other.Defaults {
				if p.Defaults[d] == "" {
					p.Defaults[d] = id
				}
			}
			for d, ready := range other.DefaultReady {
				if ready {
					if p.DefaultReady == nil {
						p.DefaultReady = map[string]bool{}
					}
					p.DefaultReady[d] = true
				}
			}
			if p.Origin != "explicit" && other.Origin == "explicit" {
				p.Origin = "explicit"
			}
			if p.CreatedAt.IsZero() || (!other.CreatedAt.IsZero() && other.CreatedAt.Before(p.CreatedAt)) {
				p.CreatedAt = other.CreatedAt
			}
			if other.UpdatedAt.After(p.UpdatedAt) {
				p.UpdatedAt = other.UpdatedAt
			}
			for id, w := range c.Workspaces {
				if w.ProjectID == b {
					w.ProjectID = a
					c.Workspaces[id] = w
				}
			}
			replacements[b] = a
			delete(c.Projects, b)
		}
		for _, key := range p.RepoKeys {
			if strings.HasPrefix(key, "git:") {
				p.Name = sessions.LocalRepoName(strings.TrimPrefix(key, "git:"))
				break
			}
		}
		c.Projects[a] = p
	}
	if len(replacements) == 0 {
		return nil
	}
	states, err := tx.States()
	if err != nil {
		return err
	}
	for _, st := range states {
		if id := replacements[st.ProjectID]; id != "" {
			st.ProjectID = id
			if err := tx.PutState(st); err != nil {
				return err
			}
		}
	}
	return coalesceProjects(tx, c)
}

// pruneOrphanProjects drops catalog projects that no session and no registered
// workspace references any more. A project with a workspace survives even when
// its last session is gone: deleting a session must not silently delete the
// operator's registered directory. It reports whether the catalog changed.
func pruneOrphanProjects(c *WorkspaceCatalog, referenced map[string]bool) bool {
	for _, w := range c.Workspaces {
		if w.ProjectID != "" {
			referenced[w.ProjectID] = true
		}
	}
	changed := false
	for id, p := range c.Projects {
		// Explicit projects are operator-owned containers; an empty project is
		// a valid place to register a workspace or create a session later.
		if p.Origin == "explicit" {
			continue
		}
		if referenced[id] {
			continue
		}
		delete(c.Projects, id)
		changed = true
	}
	return changed
}
func projectVisible(caller Caller, p Project) bool {
	if caller.Admin {
		return true
	}
	for _, key := range p.RepoKeys {
		if visible(caller, key) {
			return true
		}
	}
	return false
}
func (s *Service) Projects(ctx context.Context, caller Caller) (WorkspaceCatalog, error) {
	out := WorkspaceCatalog{Projects: map[string]Project{}, Workspaces: map[string]ProjectWorkspace{}}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		if caller.Principal == "" {
			return ErrForbidden
		}
		c, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		for id, p := range c.Projects {
			if projectVisible(caller, p) {
				out.Projects[id] = p
			}
		}
		for id, w := range c.Workspaces {
			if _, ok := out.Projects[w.ProjectID]; ok && (caller.Admin || caller.DeviceID == "" || caller.DeviceID == w.DeviceID) {
				out.Workspaces[id] = w
			}
		}
		return nil
	})
	return out, err
}

type WorkspaceCommand struct {
	Action      string `json:"action"`
	ProjectID   string `json:"projectId"`
	DeviceID    string `json:"deviceId"`
	WorkspaceID string `json:"workspaceId"`
	Path        string `json:"path"`
	LineageID   string `json:"lineageId"`
}

func (s *Service) ChangeWorkspace(ctx context.Context, caller Caller, q WorkspaceCommand) error {
	if !caller.Admin {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		c, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		p, ok := c.Projects[q.ProjectID]
		if !ok || !projectVisible(caller, p) {
			return ErrForbidden
		}
		if q.DeviceID == "" {
			return ErrConflict
		}
		w, exists := c.Workspaces[q.WorkspaceID]
		switch q.Action {
		case "register":
			if q.Path == "" || len(q.Path) > 4096 || strings.ContainsAny(q.Path, "\x00\r\n") {
				return ErrConflict
			}
			w = registerWorkspace(&c, p, q.DeviceID, q.Path, s.now().UTC())
			if w.ProjectID != p.ID {
				return ErrConflict
			}
		case "default":
			if !exists || w.DeviceID != q.DeviceID || w.ProjectID != p.ID || w.Status != "available" {
				return ErrConflict
			}
			p.Defaults[q.DeviceID] = w.ID
			if p.DefaultReady == nil {
				p.DefaultReady = map[string]bool{}
			}
			p.DefaultReady[q.DeviceID] = true
			c.Projects[p.ID] = p
		case "unregister":
			if !exists || w.DeviceID != q.DeviceID || w.ProjectID != p.ID {
				return ErrConflict
			}
			delete(c.Workspaces, w.ID)
			if p.Defaults[w.DeviceID] == w.ID {
				delete(p.Defaults, w.DeviceID)
			}
			if p.DefaultReady != nil {
				delete(p.DefaultReady, w.DeviceID)
			}
			c.Projects[p.ID] = p
			states, err := tx.States()
			if err != nil {
				return err
			}
			for _, st := range states {
				changed := false
				for device, wid := range st.WorkspaceBindings {
					if wid == w.ID {
						delete(st.WorkspaceBindings, device)
						changed = true
					}
				}
				for device, path := range st.DeviceWorkspaces {
					if device == w.DeviceID && pathKey(path) == pathKey(w.Path) {
						delete(st.DeviceWorkspaces, device)
						changed = true
					}
				}
				if changed {
					if err := tx.PutState(st); err != nil {
						return err
					}
				}
			}
		case "bind":
			st, err := tx.State(q.LineageID)
			if err != nil {
				return err
			}
			if st.ProjectID != p.ID || !visible(caller, st.RepoKey) {
				return ErrForbidden
			}
			if live(st) || st.Reservation != nil {
				return ErrConflict
			}
			if q.WorkspaceID != "" && (!exists || w.DeviceID != q.DeviceID || w.ProjectID != p.ID) {
				return ErrConflict
			}
			if st.WorkspaceBindings == nil {
				st.WorkspaceBindings = map[string]string{}
			}
			st.WorkspaceBindings[q.DeviceID] = q.WorkspaceID
			delete(st.DeviceWorkspaces, q.DeviceID)
			if q.WorkspaceID != "" {
				if st.DeviceWorkspaces == nil {
					st.DeviceWorkspaces = map[string]string{}
				}
				st.DeviceWorkspaces[q.DeviceID] = w.Path
			}
			if err = tx.PutState(st); err != nil {
				return err
			}
		default:
			return ErrConflict
		}
		return tx.PutWorkspaceCatalog(c)
	})
}
func (s *Service) ReportWorkspaces(ctx context.Context, caller Caller, rt Runtime, reports []ProjectWorkspace) error {
	if caller.DeviceID == "" || caller.DeviceID != rt.DeviceID || len(reports) > 1000 {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		current, err := tx.Runtime(rt.DeviceID)
		if err != nil {
			return err
		}
		if current != rt {
			return ErrFenced
		}
		c, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		aliases := map[string]string{}
		for _, r := range reports {
			if id := aliases[r.ID]; id != "" {
				r.ID = id
			}
			w, ok := c.Workspaces[r.ID]
			p := c.Projects[w.ProjectID]
			if !ok || w.DeviceID != rt.DeviceID || !projectVisible(caller, p) {
				return ErrForbidden
			}
			if r.Path == "" || len(r.Path) > 4096 || len(r.Error) > 4096 {
				return ErrConflict
			}
			if r.Status != "available" && r.Status != "failed" {
				return ErrConflict
			}
			for _, other := range c.Workspaces {
				if other.ID != w.ID && other.DeviceID == w.DeviceID && pathKey(other.Path) == pathKey(r.Path) {
					if other.ProjectID != w.ProjectID {
						return ErrConflict
					}
					states, err := tx.States()
					if err != nil {
						return err
					}
					for _, st := range states {
						changed := false
						for d, id := range st.WorkspaceBindings {
							if id == w.ID {
								st.WorkspaceBindings[d] = other.ID
								changed = true
							}
						}
						for id, run := range st.Runs {
							if run.WorkspaceID == w.ID {
								run.WorkspaceID = other.ID
								st.Runs[id] = run
								changed = true
							}
						}
						if changed {
							if err := tx.PutState(st); err != nil {
								return err
							}
						}
					}
					for d, id := range p.Defaults {
						if id == w.ID {
							p.Defaults[d] = other.ID
						}
					}
					c.Projects[p.ID] = p
					delete(c.Workspaces, w.ID)
					aliases[w.ID] = other.ID
					w = other
					break
				}
			}
			w.Path, w.CommonDir, w.Kind, w.RepoKey, w.Status, w.Error, w.Head, w.Dirty, w.Managed, w.Empty, w.Files, w.ObservedAt = r.Path, r.CommonDir, r.Kind, r.RepoKey, r.Status, r.Error, r.Head, r.Dirty, r.Managed, r.Empty, r.Files, s.now().UTC()
			c.Workspaces[w.ID] = w
			if r.RepoKey != "" && !includes(p.RepoKeys, r.RepoKey) {
				p.RepoKeys = append(p.RepoKeys, r.RepoKey)
				if p.Origin != "explicit" && strings.HasPrefix(r.RepoKey, "git:") {
					p.Name = sessions.LocalRepoName(strings.TrimPrefix(r.RepoKey, "git:"))
				}
				c.Projects[p.ID] = p
			}
		}
		// Initial migration may discover several paths at once. Prefer a normal
		// repository, then the earliest stable registration. Never change a
		// previously confirmed or manually selected default after later scans.
		for id, p := range c.Projects {
			if p.DefaultReady[rt.DeviceID] {
				continue
			}
			var candidates []ProjectWorkspace
			for _, w := range c.Workspaces {
				if w.ProjectID == id && w.DeviceID == rt.DeviceID && w.Status == "available" {
					candidates = append(candidates, w)
				}
			}
			sort.Slice(candidates, func(i, j int) bool {
				a, b := candidates[i], candidates[j]
				if (a.Kind == "repository") != (b.Kind == "repository") {
					return a.Kind == "repository"
				}
				if !a.CreatedAt.Equal(b.CreatedAt) {
					return a.CreatedAt.Before(b.CreatedAt)
				}
				return a.ID < b.ID
			})
			if len(candidates) > 0 {
				p.Defaults[rt.DeviceID] = candidates[0].ID
				if p.DefaultReady == nil {
					p.DefaultReady = map[string]bool{}
				}
				p.DefaultReady[rt.DeviceID] = true
				c.Projects[id] = p
			}
		}
		return tx.PutWorkspaceCatalog(c)
	})
}

// RequestIntegrationAbort is an explicit cleanup request for a stopped attempt.
// Completion is reported by its Runner; a click never claims Git was reverted.
func (s *Service) RequestIntegrationAbort(ctx context.Context, caller Caller, id, runID string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		st, err := tx.State(id)
		if err != nil {
			return err
		}
		if !visible(caller, st.RepoKey) {
			return ErrForbidden
		}
		r, ok := st.Runs[runID]
		if !ok || (r.State != "stopped" && r.State != "not_started") || st.CurrentRun != runID || live(st) || st.Reservation != nil {
			return ErrConflict
		}
		if r.AbortIntegration == "done" || r.AbortIntegration == "pending" {
			return nil
		}
		r.AbortIntegration = "pending"
		r.AbortAttempt++
		r.AbortMessage = ""
		st.Runs[runID] = r
		return tx.PutState(st)
	})
}
