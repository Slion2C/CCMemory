package app

import (
	"context"
	"path/filepath"
	"sync"

	"agentrepo/internal/agents"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
)

// Both the compatibility directory and the protocol view share discovery.
// Snapshot is memory-only. Only Scan discovers files and probes Git.
type runnerSource struct {
	worktreeRoots []string
	roots         []sessions.Root
	dir           string
	all           bool
	fast          bool
	discovery     *runnerDiscovery
	once          sync.Once
}
type runnerDiscovery struct {
	mu         sync.RWMutex
	catalogs   map[string]*sessionfs.Catalog
	raw        []sessions.Session
	enriched   []sessions.Session
	workspaces []sessions.RepoWorkspace
	device     string
	revision   uint64
}

func (s *runnerSource) scanCache() *runnerDiscovery {
	s.once.Do(func() {
		if s.discovery == nil {
			s.discovery = &runnerDiscovery{}
		}
	})
	return s.discovery
}
func (s *runnerSource) Scan(ctx context.Context, device string) error {
	d := s.scanCache()
	d.mu.Lock()
	defer d.mu.Unlock()
	roots := append([]sessions.Root{}, s.roots...)
	paths, err := filepath.Glob(filepath.Join(s.dir, "runner", "homes", "*", "*"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		agent := filepath.Base(path)
		if agent == "codex" || agent == "claude" {
			roots = append(roots, sessions.Root{Agent: agent, Home: path})
		}
	}
	if d.catalogs == nil {
		d.catalogs = map[string]*sessionfs.Catalog{}
	}
	raw := []sessions.Session{}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := root.Agent + "\x00" + root.Home
		catalog := d.catalogs[key]
		if catalog == nil {
			catalog = sessionfs.New([]sessions.Root{root}, agents.Transcripts()...)
			d.catalogs[key] = catalog
		}
		items, _ := catalog.Refresh()
		raw = append(raw, items...)
	}
	enriched, workspaces := gitmeta.Enrich(ctx, device, raw)
	// The Hub indexes the snapshot by the session's exact CWD. An explicit
	// restore clone may already have been discovered through a local session.
	seen := make(map[string]bool, len(workspaces))
	for _, w := range workspaces {
		seen[w.CWD] = true
	}
	for _, dir := range s.worktreeRoots {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		w := gitmeta.ProbeDirectory(ctx, device, dir)
		if w.IsGit {
			workspaces = append(workspaces, w)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.raw, d.enriched, d.workspaces, d.device = raw, enriched, workspaces, device
	d.revision++
	return nil
}
func (s *runnerSource) Snapshot(ctx context.Context, device string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	d := s.scanCache()
	d.mu.RLock()
	defer d.mu.RUnlock()
	items := d.enriched
	if s.fast {
		items = d.raw
	}
	out := make([]sessions.Session, 0, len(items))
	index := map[string]int{}
	for _, item := range items {
		if at, ok := index[item.Key]; ok && !s.all {
			out[at] = item
		} else {
			index[item.Key] = len(out)
			out = append(out, item)
		}
	}
	workspaces := append([]sessions.RepoWorkspace{}, d.workspaces...)
	if s.fast {
		for i := range out {
			w := sessions.ScopeWorkspace(device, sessions.RepoWorkspace{CWD: out[i].CWD})
			out[i].RepoKey, out[i].RepoName, out[i].DeviceID = w.RepoKey, w.RepoName, device
		}
	}
	return out, workspaces, nil
}
func (s *runnerSource) ScanRevision() uint64 {
	d := s.scanCache()
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.revision
}

// Remember registers a specific file created/restored by a managed operation.
// It never discovers unrelated local sessions or walks a native home.
func (s *runnerSource) Remember(item sessions.Session) {
	d := s.scanCache()
	d.mu.Lock()
	defer d.mu.Unlock()
	put := func(items []sessions.Session, item sessions.Session) []sessions.Session {
		for i := range items {
			if items[i].File == item.File {
				items[i] = item
				return items
			}
		}
		return append(items, item)
	}
	d.raw = put(d.raw, item)
	w := sessions.ScopeWorkspace(d.device, sessions.RepoWorkspace{CWD: item.CWD})
	item.RepoKey, item.RepoName, item.DeviceID = w.RepoKey, w.RepoName, d.device
	d.enriched = put(d.enriched, item)
	found := false
	for _, old := range d.workspaces {
		if old.CWD == w.CWD {
			found = true
			break
		}
	}
	if !found {
		d.workspaces = append(d.workspaces, w)
	}
	d.revision++
}
