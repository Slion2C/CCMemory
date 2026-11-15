package sessionfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	sessions "agentrepo/internal/sessions"
)

const defaultMaterializeTimeout = 30 * time.Second

// DerivedBase is the directory under an AgentRepo data directory that holds
// every derived transcript. It is rebuildable and never a second authority.
func DerivedBase(dataDir string) string { return filepath.Join(dataDir, "derived") }

// DerivedRoot returns the per-Agent, per-native-home directory under base
// where materializing adapters store derived JSONL transcripts.
func DerivedRoot(base, agent, home string) string {
	if base == "" {
		return ""
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = filepath.Clean(home)
	} else {
		abs = filepath.Clean(abs)
	}
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(base, agent, hex.EncodeToString(sum[:])[:16])
}

// Catalog is a concurrency-safe, read-only index of native sessions.
type Catalog struct {
	adapters           map[string]sessions.TranscriptAdapter
	mu                 sync.RWMutex
	Roots              []sessions.Root
	DerivedDir         string
	MaterializeTimeout time.Duration
	// matMu serializes derived-log synchronization so two Refresh calls never
	// write the same derived files at once. It is separate from mu: a slow
	// native export must not block List, Get or history reads.
	matMu sync.Mutex
	items map[string]sessions.Session
	cache map[string]cachedSession
	// warningDetails is the machine-readable companion of the last Refresh
	// warnings, so the API can expose stable kinds without parsing messages.
	warningDetails []sessions.WarningDetail
}

// cachedSession keeps the last inspection of one transcript so a rescan of an
// unchanged file costs one stat, and its warnings stay stable between scans.
type cachedSession struct {
	session  sessions.Session
	warnings []string
	details  []sessions.WarningDetail
}

// New creates an empty catalog. Call Refresh before listing.
func New(roots []sessions.Root, adapters ...sessions.TranscriptAdapter) *Catalog {
	registry := make(map[string]sessions.TranscriptAdapter, len(adapters))
	for _, a := range adapters {
		registry[a.Name()] = a
	}
	return &Catalog{
		Roots:    roots,
		adapters: registry,
		items:    map[string]sessions.Session{},
		cache:    map[string]cachedSession{},
	}
}

// Refresh rescans every configured root and replaces the in-memory index.
// It returns the new session list and non-fatal warnings for unreadable,
// corrupt or unsupported records. The scan is strictly read-only.
func (c *Catalog) Refresh() ([]sessions.Session, []string) {
	synced := c.materializeRoots()

	c.mu.Lock()
	defer c.mu.Unlock()

	next := map[string]sessions.Session{}
	nextCache := map[string]cachedSession{}
	warnings := []string{}
	details := []sessions.WarningDetail{}

	for _, root := range c.Roots {
		adapter, ok := c.adapters[root.Agent]
		if !ok {
			problem := sessions.NewUnsupportedAgentWarning(root.Agent)
			message := fmt.Sprintf("%s（目录 %s）", problem.Detail, root.Home)
			warnings = append(warnings, message)
			details = append(details, sessions.WarningDetail{Kind: string(problem.Kind), Message: message})
			continue
		}
		rootWarnings, rootDetails := c.scanRoot(root, adapter, synced[rootKey(root)], next, nextCache)
		warnings = append(warnings, rootWarnings...)
		details = append(details, rootDetails...)
	}

	c.items = next
	c.cache = nextCache
	c.warningDetails = details
	return c.listLocked(), warnings
}

// materialized is the outcome of one root's derived-log synchronization.
type materialized struct {
	warnings []sessions.Warning
	err      error
}

func rootKey(root sessions.Root) [2]string { return [2]string{root.Agent, root.Home} }

// materializeRoots synchronizes the derived logs of every materializing root
// before the catalog lock is taken. Roots whose native home is absent, or
// whose catalog has no derived directory, are left to scanRoot.
func (c *Catalog) materializeRoots() map[[2]string]materialized {
	out := map[[2]string]materialized{}
	if c.DerivedDir == "" {
		return out
	}
	c.matMu.Lock()
	defer c.matMu.Unlock()
	timeout := c.MaterializeTimeout
	if timeout <= 0 {
		timeout = defaultMaterializeTimeout
	}
	for _, root := range c.Roots {
		materializer, ok := c.adapters[root.Agent].(sessions.TranscriptMaterializer)
		if !ok {
			continue
		}
		if st, err := os.Lstat(root.Home); err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		warnings, err := materializer.Materialize(ctx, root.Home, DerivedRoot(c.DerivedDir, root.Agent, root.Home))
		cancel()
		out[rootKey(root)] = materialized{warnings: warnings, err: err}
	}
	return out
}

// WarningDetails returns the machine-readable kinds of the warnings produced by
// the most recent Refresh. It is intentionally separate from the string list so
// the existing warnings contract stays unchanged.
func (c *Catalog) WarningDetails() []sessions.WarningDetail {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]sessions.WarningDetail, len(c.warningDetails))
	copy(out, c.warningDetails)
	return out
}

// scanRoot walks one native home generically. Traversal, including the
// no-symlink guarantee, is identical for every Agent; the adapter decides
// which paths are transcripts and how to read them. Warnings are returned as
// strings for the existing API and as machine-readable details for callers that
// need the stable kind.
func (c *Catalog) scanRoot(root sessions.Root, adapter sessions.TranscriptAdapter, synced materialized, next map[string]sessions.Session, nextCache map[string]cachedSession) ([]string, []sessions.WarningDetail) {
	warnings := []string{}
	details := []sessions.WarningDetail{}
	addDetail := func(message string, kind sessions.WarningKind) {
		warnings = append(warnings, message)
		if kind != "" {
			details = append(details, sessions.WarningDetail{Kind: string(kind), Message: message})
		}
	}

	// Check the configured home itself before resolving children: a linked
	// native home would otherwise be silently traversed.
	if st, err := os.Lstat(root.Home); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return []string{adapter.Name() + ": 原生目录必须是普通目录，不能是符号链接"}, details
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else {
		return []string{fmt.Sprintf("无法读取 %s: %v", root.Home, err)}, details
	}

	scanHome := root.Home
	if _, isMaterializer := adapter.(sessions.TranscriptMaterializer); isMaterializer {
		if c.DerivedDir == "" {
			return []string{fmt.Sprintf("%s: 未配置派生会话目录，已跳过", adapter.Name())}, details
		}
		derivedRoot := DerivedRoot(c.DerivedDir, adapter.Name(), root.Home)
		matWarnings, matErr := synced.warnings, synced.err
		for _, problem := range matWarnings {
			if problem.Detail == "" {
				continue
			}
			message := problem.Detail
			if !strings.HasPrefix(message, adapter.Name()+":") {
				message = fmt.Sprintf("%s: %s", adapter.Name(), message)
			}
			addDetail(message, problem.Kind)
		}
		if matErr != nil {
			addDetail(fmt.Sprintf("%s: 同步派生会话失败，沿用上次结果：%v", adapter.Name(), matErr), "")
		}
		if st, err := os.Lstat(derivedRoot); err == nil {
			if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
				addDetail(adapter.Name()+": 派生目录必须是普通目录，不能是符号链接", "")
				return warnings, details
			}
		} else if errors.Is(err, os.ErrNotExist) {
			return warnings, details
		} else {
			addDetail(fmt.Sprintf("无法读取 %s: %v", derivedRoot, err), "")
			return warnings, details
		}
		scanHome = derivedRoot
	}

	rootPath := adapter.RootDir(scanHome)
	if st, err := os.Lstat(rootPath); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			addDetail(adapter.Name()+": 会话根目录必须是普通目录，不能是符号链接", "")
			return warnings, details
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return warnings, details
	} else {
		addDetail(fmt.Sprintf("无法读取 %s: %v", rootPath, err), "")
		return warnings, details
	}

	titles := adapter.Titles(scanHome)
	err := filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if !errors.Is(walkErr, os.ErrNotExist) {
				addDetail(fmt.Sprintf("无法读取 %s: %v", path, walkErr), "")
			}
			return nil
		}
		// WalkDir does not follow links, but be explicit: symlinked files and
		// directories are never opened.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootPath, path)
		if err != nil || rel == "." {
			return nil
		}
		if !adapter.Match(filepath.ToSlash(rel)) {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			addDetail(fmt.Sprintf("%s: %v", d.Name(), err), "")
			return nil
		}

		cached, ok := c.cache[path]
		if !ok || cached.session.Size != st.Size() || !cached.session.Updated.Equal(st.ModTime().UTC()) {
			info, problems, err := adapter.Inspect(path, st.Size())
			problemMessages := make([]string, 0, len(problems))
			problemDetails := make([]sessions.WarningDetail, 0, len(problems))
			for _, problem := range problems {
				message := fmt.Sprintf("%s: %s: %s", adapter.Name(), path, problem.Detail)
				problemMessages = append(problemMessages, message)
				problemDetails = append(problemDetails, sessions.WarningDetail{Kind: string(problem.Kind), Message: message})
			}
			if err != nil {
				// Unreadable records never hide the rest of the directory: the
				// file is skipped with a warning and the scan continues.
				warnings = append(warnings, problemMessages...)
				details = append(details, problemDetails...)
				message := fmt.Sprintf("%s: %s: %v", adapter.Name(), d.Name(), err)
				kind := sessions.WarningKind("")
				if errors.Is(err, sessions.ErrMissingSessionID) {
					kind = sessions.InvalidID
				}
				addDetail(message, kind)
				return nil
			}
			if info.Excluded {
				// Sub-agent transcripts are internal and never warned about.
				return nil
			}
			if !sessions.ValidSessionIDFor(adapter, info.ID) {
				// The session key and resume command require a valid native ID;
				// a native file with any other identity stays untouched but unlisted.
				warnings = append(warnings, problemMessages...)
				details = append(details, problemDetails...)
				problem := sessions.NewInvalidIDWarning(info.ID)
				addDetail(fmt.Sprintf("%s: %s: %s", adapter.Name(), path, problem.Detail), problem.Kind)
				return nil
			}
			cached = cachedSession{
				session: sessions.Session{
					Key:     sessions.Key(adapter.Name(), info.ID),
					ID:      info.ID,
					Agent:   adapter.Name(),
					Title:   info.Title,
					CWD:     info.CWD,
					File:    path,
					Home:    root.Home,
					Updated: st.ModTime().UTC(),
					Size:    st.Size(),
				},
				warnings: problemMessages,
				details:  problemDetails,
			}
		}

		session := cached.session
		warnings = append(warnings, cached.warnings...)
		details = append(details, cached.details...)
		if title := titles[session.ID]; title != "" {
			session.Title = title
		}
		// Shared presentation defaults; no Agent-specific knowledge here.
		if session.Title == "" {
			session.Title = "未命名会话"
		}
		if session.CWD == "" {
			session.Project = "未知工作目录"
		} else {
			// Group by the complete native working directory. Full paths stay
			// distinguishable instead of colliding on a shared basename.
			session.Project = session.CWD
		}
		cached.session = session
		nextCache[path] = cached
		if old, exists := next[session.Key]; !exists || old.Updated.Before(session.Updated) {
			next[session.Key] = session
		}
		return nil
	})
	if err != nil {
		addDetail(err.Error(), "")
	}
	return warnings, details
}

func (c *Catalog) listLocked() []sessions.Session {
	out := make([]sessions.Session, 0, len(c.items))
	for _, s := range c.items {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Updated.Equal(out[j].Updated) {
			return out[i].Key < out[j].Key
		}
		return out[i].Updated.After(out[j].Updated)
	})
	return out
}

// List returns the cached sessions, newest first.
func (c *Catalog) List() []sessions.Session {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.listLocked()
}

// Get returns one cached session by platform key.
func (c *Catalog) Get(key string) (sessions.Session, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, ok := c.items[key]
	return s, ok
}
