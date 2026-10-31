// Package sessions is a read-only view over native Agent transcripts.
//
// The catalog only ever opens native files for reading. It never writes,
// renames or touches the modification time of a transcript, and it never
// follows symbolic links while scanning. Agent-specific formats live in
// internal/agents; this package only composes the shared session shape.
package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"agentrepo/internal/agents"
)

// Session is one native Agent conversation, described by the shared web API
// contract.
type Session struct {
	Key      string    `json:"key"`
	ID       string    `json:"id"`
	Agent    string    `json:"agent"`
	Title    string    `json:"title"`
	CWD      string    `json:"cwd"`
	Project  string    `json:"project"`
	Updated  time.Time `json:"updated"`
	Size     int64     `json:"size"`
	Favorite bool      `json:"favorite"`
	Hidden   bool      `json:"hidden"`

	// File and Home are internal handles for later history/terminal tickets and
	// are deliberately not serialized.
	File string `json:"-"`
	Home string `json:"-"`
}

// Root is one native Agent home directory to scan.
type Root struct {
	Agent string
	Home  string
}

// Catalog is a concurrency-safe, read-only index of native sessions.
type Catalog struct {
	mu    sync.RWMutex
	Roots []Root
	items map[string]Session
	cache map[string]cachedSession
	// warningDetails is the machine-readable companion of the last Refresh
	// warnings, so the API can expose stable kinds without parsing messages.
	warningDetails []agents.WarningDetail
}

// cachedSession keeps the last inspection of one transcript so a rescan of an
// unchanged file costs one stat, and its warnings stay stable between scans.
type cachedSession struct {
	session  Session
	warnings []string
	details  []agents.WarningDetail
}

// New creates an empty catalog. Call Refresh before listing.
func New(roots []Root) *Catalog {
	return &Catalog{
		Roots: roots,
		items: map[string]Session{},
		cache: map[string]cachedSession{},
	}
}

// Key derives the stable platform key from the native identity.
func Key(agent, id string) string {
	sum := sha256.Sum256([]byte(agent + ":" + id))
	return hex.EncodeToString(sum[:16])
}

// Refresh rescans every configured root and replaces the in-memory index.
// It returns the new session list and non-fatal warnings for unreadable,
// corrupt or unsupported records. The scan is strictly read-only.
func (c *Catalog) Refresh() ([]Session, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	next := map[string]Session{}
	nextCache := map[string]cachedSession{}
	warnings := []string{}
	details := []agents.WarningDetail{}

	for _, root := range c.Roots {
		adapter, ok := agents.For(root.Agent)
		if !ok {
			problem := agents.NewUnsupportedAgentWarning(root.Agent)
			message := fmt.Sprintf("%s（目录 %s）", problem.Detail, root.Home)
			warnings = append(warnings, message)
			details = append(details, agents.WarningDetail{Kind: string(problem.Kind), Message: message})
			continue
		}
		rootWarnings, rootDetails := c.scanRoot(root, adapter, next, nextCache)
		warnings = append(warnings, rootWarnings...)
		details = append(details, rootDetails...)
	}

	c.items = next
	c.cache = nextCache
	c.warningDetails = details
	return c.listLocked(), warnings
}

// WarningDetails returns the machine-readable kinds of the warnings produced by
// the most recent Refresh. It is intentionally separate from the string list so
// the existing warnings contract stays unchanged.
func (c *Catalog) WarningDetails() []agents.WarningDetail {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]agents.WarningDetail, len(c.warningDetails))
	copy(out, c.warningDetails)
	return out
}

// scanRoot walks one native home generically. Traversal, including the
// no-symlink guarantee, is identical for every Agent; the adapter decides
// which paths are transcripts and how to read them. Warnings are returned as
// strings for the existing API and as machine-readable details for callers that
// need the stable kind.
func (c *Catalog) scanRoot(root Root, adapter agents.Adapter, next map[string]Session, nextCache map[string]cachedSession) ([]string, []agents.WarningDetail) {
	warnings := []string{}
	details := []agents.WarningDetail{}
	addDetail := func(message string, kind agents.WarningKind) {
		warnings = append(warnings, message)
		if kind != "" {
			details = append(details, agents.WarningDetail{Kind: string(kind), Message: message})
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

	rootPath := adapter.RootDir(root.Home)
	if st, err := os.Lstat(rootPath); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return []string{adapter.Name() + ": 会话根目录必须是普通目录，不能是符号链接"}, details
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else {
		return []string{fmt.Sprintf("无法读取 %s: %v", rootPath, err)}, details
	}

	titles := adapter.Titles(root.Home)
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
			problemDetails := make([]agents.WarningDetail, 0, len(problems))
			for _, problem := range problems {
				message := fmt.Sprintf("%s: %s: %s", adapter.Name(), path, problem.Detail)
				problemMessages = append(problemMessages, message)
				problemDetails = append(problemDetails, agents.WarningDetail{Kind: string(problem.Kind), Message: message})
			}
			if err != nil {
				// Unreadable records never hide the rest of the directory: the
				// file is skipped with a warning and the scan continues.
				warnings = append(warnings, problemMessages...)
				details = append(details, problemDetails...)
				message := fmt.Sprintf("%s: %s: %v", adapter.Name(), d.Name(), err)
				kind := agents.WarningKind("")
				if errors.Is(err, agents.ErrMissingSessionID) {
					kind = agents.InvalidID
				}
				addDetail(message, kind)
				return nil
			}
			if info.Excluded {
				// Sub-agent transcripts are internal and never warned about.
				return nil
			}
			if !agents.ValidSessionID(info.ID) {
				// The session key and resume command require a UUID; a native
				// file with any other identity stays untouched but unlisted.
				warnings = append(warnings, problemMessages...)
				details = append(details, problemDetails...)
				problem := agents.NewInvalidIDWarning(info.ID)
				addDetail(fmt.Sprintf("%s: %s: %s", adapter.Name(), path, problem.Detail), problem.Kind)
				return nil
			}
			cached = cachedSession{
				session: Session{
					Key:     Key(adapter.Name(), info.ID),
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

func (c *Catalog) listLocked() []Session {
	out := make([]Session, 0, len(c.items))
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
func (c *Catalog) List() []Session {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.listLocked()
}

// Get returns one cached session by platform key.
func (c *Catalog) Get(key string) (Session, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, ok := c.items[key]
	return s, ok
}
