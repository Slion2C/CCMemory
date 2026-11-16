package runnerengine

import (
	"context"
	"path/filepath"
	"sync"

	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
)

// Both the compatibility directory and the protocol view share discovery.
// Snapshot is memory-only. Only Scan discovers files and probes Git.
type Source struct {
	Roots       []sessions.Root
	Transcripts []sessions.TranscriptAdapter
	Dir         string
	NativeHome  func(agent, root string) string
	All         bool
	Fast        bool
	discovery   *discovery
	once        sync.Once
}

// ProtocolView returns the protocol-facing view over the same discovery cache.
func (s *Source) ProtocolView() *Source {
	return &Source{Roots: s.Roots, Transcripts: s.Transcripts, Dir: s.Dir, NativeHome: s.NativeHome, All: true, Fast: true, discovery: s.scanCache()}
}

type discovery struct {
	mu         sync.RWMutex
	catalogs   map[string]*sessionfs.Catalog
	raw        []sessions.Session
	enriched   []sessions.Session
	workspaces []sessions.RepoWorkspace
	device     string
	revision   uint64
}

func (s *Source) scanCache() *discovery {
	s.once.Do(func() {
		if s.discovery == nil {
			s.discovery = &discovery{}
		}
	})
	return s.discovery
}
func (s *Source) Scan(ctx context.Context, device string) error {
	d := s.scanCache()
	d.mu.Lock()
	defer d.mu.Unlock()
	roots := append([]sessions.Root{}, s.Roots...)
	paths, err := filepath.Glob(filepath.Join(s.Dir, "runner", "homes", "*", "*"))
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(s.Transcripts))
	for _, adapter := range s.Transcripts {
		if adapter != nil {
			known[adapter.Name()] = true
		}
	}
	for _, path := range paths {
		agent := filepath.Base(path)
		if known[agent] {
			home := path
			if s.NativeHome != nil {
				home = s.NativeHome(agent, path)
			}
			// Agents without per-run isolated homes (e.g. OpenCode per ADR-0007 §3)
			// resolve NativeHome outside the runner home dir; avoid adding a scan
			// root per runner/homes/*/<agent> entry.
			if !safefs.WithinOrEqual(path, home) {
				continue
			}
			roots = append(roots, sessions.Root{Agent: agent, Home: home})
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
			catalog = sessionfs.New([]sessions.Root{root}, s.Transcripts...)
			if s.Dir != "" {
				catalog.DerivedDir = sessionfs.DerivedBase(s.Dir)
			}
			d.catalogs[key] = catalog
		}
		items, _ := catalog.Refresh()
		raw = append(raw, items...)
	}
	enriched, workspaces := gitmeta.Enrich(ctx, device, raw)
	if err := ctx.Err(); err != nil {
		return err
	}
	d.raw, d.enriched, d.workspaces, d.device = raw, enriched, workspaces, device
	d.revision++
	return nil
}
func (s *Source) Snapshot(ctx context.Context, device string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	d := s.scanCache()
	d.mu.RLock()
	defer d.mu.RUnlock()
	items := d.enriched
	if s.Fast {
		items = d.raw
	}
	out := make([]sessions.Session, 0, len(items))
	index := map[string]int{}
	for _, item := range items {
		if at, ok := index[item.Key]; ok && !s.All {
			out[at] = item
		} else {
			index[item.Key] = len(out)
			out = append(out, item)
		}
	}
	workspaces := append([]sessions.RepoWorkspace{}, d.workspaces...)
	if s.Fast {
		for i := range out {
			w := sessions.ScopeWorkspace(device, sessions.RepoWorkspace{CWD: out[i].CWD})
			out[i].RepoKey, out[i].RepoName, out[i].DeviceID = w.RepoKey, w.RepoName, device
		}
	}
	return out, workspaces, nil
}
func (s *Source) ScanRevision() uint64 {
	d := s.scanCache()
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.revision
}

// Remember registers a specific file created/restored by a managed operation.
// It never discovers unrelated local sessions or walks a native home.
func (s *Source) Remember(item sessions.Session) {
	d := s.scanCache()
	d.mu.Lock()
	defer d.mu.Unlock()
	put := func(items []sessions.Session, item sessions.Session) []sessions.Session {
		for i := range items {
			// Match the catalog's one-session-per-home rule. A restore can move
			// the same UUID to another project directory (including a Windows
			// long-path spelling), while retaining the old native file on disk.
			if items[i].File == item.File || (items[i].Key == item.Key && pathidentity.SameExisting(items[i].Home, item.Home)) {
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
