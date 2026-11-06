package lineage

import (
	"agentrepo/internal/sessions"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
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

func stableID(prefix, value string) string {
	s := sha256.Sum256([]byte(value))
	return prefix + hex.EncodeToString(s[:16])
}
func includes(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func pathKey(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if len(p) > 1 && p[1] == ':' || strings.HasPrefix(p, "//") {
		p = strings.ToLower(p)
	}
	return strings.TrimRight(p, "/")
}
func catalogProject(c WorkspaceCatalog, st State) Project {
	if p, ok := c.Projects[st.ProjectID]; ok {
		return p
	}
	keys := []string{st.RepoKey}
	for _, cp := range st.Checkpoints {
		if cp.Workspace != nil && cp.Workspace.RepoKey != "" {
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
				return p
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
	return Project{ID: stableID("project-", st.RepoKey), Name: name, RepoKeys: keys, Defaults: map[string]string{}}
}
func registerWorkspace(c *WorkspaceCatalog, p Project, device, path string, now time.Time) ProjectWorkspace {
	for _, w := range c.Workspaces {
		if w.DeviceID == device && pathKey(w.Path) == pathKey(path) {
			return w
		}
	}
	w := ProjectWorkspace{ID: stableID("workspace-", device+"\x00"+pathKey(path)), ProjectID: p.ID, DeviceID: device, Path: path, Kind: "repository", Status: "pending", CreatedAt: now}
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
	for _, st := range states {
		original, _ := json.Marshal(st)
		p := catalogProject(c, st)
		if p.Defaults == nil {
			p.Defaults = map[string]string{}
		}
		if !includes(p.RepoKeys, st.RepoKey) {
			p.RepoKeys = append(p.RepoKeys, st.RepoKey)
		}
		for _, cp := range st.Checkpoints {
			if cp.Workspace != nil && !includes(p.RepoKeys, cp.Workspace.RepoKey) {
				p.RepoKeys = append(p.RepoKeys, cp.Workspace.RepoKey)
				if strings.HasPrefix(cp.Workspace.RepoKey, "git:") {
					p.Name = sessions.LocalRepoName(strings.TrimPrefix(cp.Workspace.RepoKey, "git:"))
				}
			}
		}
		c.Projects[p.ID] = p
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
		updated, _ := json.Marshal(st)
		if string(original) != string(updated) {
			if err = tx.PutState(st); err != nil {
				return c, err
			}
		}
	}
	if err := coalesceProjects(tx, &c); err != nil {
		return c, err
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
func projectVisible(caller Caller, p Project) bool {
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
			w.Path, w.CommonDir, w.Kind, w.Status, w.Error, w.Head, w.Dirty, w.ObservedAt = r.Path, r.CommonDir, r.Kind, r.Status, r.Error, r.Head, r.Dirty, s.now().UTC()
			c.Workspaces[w.ID] = w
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
