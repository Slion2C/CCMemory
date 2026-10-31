// Package sessions is a read-only view over native Agent transcripts.
//
// The catalog only ever opens native files for reading. It never writes,
// renames or touches the modification time of a transcript, and it never
// follows symbolic links while scanning.
package sessions

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// maxLine bounds a single JSONL record. A record larger than this is skipped.
const maxLine = 16 << 20

// inspectWindow bounds how much of a transcript is read while building the
// catalog entry. Session metadata and the first genuine user prompt live at the
// beginning of a native transcript.
const inspectWindow = 256 << 10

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
	cache map[string]Session
}

// New creates an empty catalog. Call Refresh before listing.
func New(roots []Root) *Catalog {
	return &Catalog{
		Roots: roots,
		items: map[string]Session{},
		cache: map[string]Session{},
	}
}

// Key derives the stable platform key from the native identity.
func Key(agent, id string) string {
	sum := sha256.Sum256([]byte(agent + ":" + id))
	return hex.EncodeToString(sum[:16])
}

// Refresh rescans every configured root and replaces the in-memory index.
// It returns the new session list and non-fatal warnings for unreadable or
// unsupported records. The scan is strictly read-only.
func (c *Catalog) Refresh() ([]Session, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	next := map[string]Session{}
	nextCache := map[string]Session{}
	warnings := []string{}

	for _, root := range c.Roots {
		if root.Agent != "codex" {
			// Later tickets add more Agent adapters; unknown roots are ignored
			// rather than misread as Codex transcripts.
			continue
		}
		warnings = append(warnings, c.scanCodex(root, next, nextCache)...)
	}

	c.items = next
	c.cache = nextCache
	return c.listLocked(), warnings
}

func (c *Catalog) scanCodex(root Root, next, nextCache map[string]Session) []string {
	var warnings []string
	// Check the configured home itself before resolving children: a linked
	// CODEX_HOME would otherwise be silently traversed.
	if st, err := os.Lstat(root.Home); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return []string{root.Agent + ": 原生目录必须是普通目录，不能是符号链接"}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil
	} else {
		return []string{fmt.Sprintf("无法读取 %s: %v", root.Home, err)}
	}

	rootPath := filepath.Join(root.Home, "sessions")
	if st, err := os.Lstat(rootPath); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return []string{root.Agent + ": 会话根目录必须是普通目录，不能是符号链接"}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil
	} else {
		return []string{fmt.Sprintf("无法读取 %s: %v", rootPath, err)}
	}

	titles := readCodexTitles(filepath.Join(root.Home, "session_index.jsonl"))
	err := filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if !errors.Is(walkErr, os.ErrNotExist) {
				warnings = append(warnings, fmt.Sprintf("无法读取 %s: %v", path, walkErr))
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
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", d.Name(), err))
			return nil
		}
		s, ok := c.cache[path]
		if !ok || s.Size != st.Size() || !s.Updated.Equal(st.ModTime()) {
			s, err = inspectCodex(path, root, st)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: %v", d.Name(), err))
				return nil
			}
		}
		if s.ID == "" {
			return nil
		}
		if title := titles[s.ID]; title != "" {
			s.Title = title
		}
		nextCache[path] = s
		if old, exists := next[s.Key]; !exists || old.Updated.Before(s.Updated) {
			next[s.Key] = s
		}
		return nil
	})
	if err != nil {
		warnings = append(warnings, err.Error())
	}
	return warnings
}

// readCodexTitles reads the optional user-visible names from session_index.jsonl.
func readCodexTitles(path string) map[string]string {
	out := map[string]string{}
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()

	scan := bufio.NewScanner(io.LimitReader(f, maxLine))
	scan.Buffer(make([]byte, 4096), maxLine)
	for scan.Scan() {
		var title struct {
			ID   string `json:"id"`
			Name string `json:"thread_name"`
		}
		if json.Unmarshal(scan.Bytes(), &title) == nil && title.ID != "" && title.Name != "" {
			out[title.ID] = title.Name
		}
	}
	return out
}

// inspectCodex derives one catalog entry from a native Codex JSONL transcript.
// It reads at most inspectWindow bytes and never writes to the file.
func inspectCodex(path string, root Root, st fs.FileInfo) (Session, error) {
	s := Session{
		Agent:   root.Agent,
		File:    path,
		Home:    root.Home,
		Updated: st.ModTime().UTC(),
		Size:    st.Size(),
	}
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()

	scan := bufio.NewScanner(io.LimitReader(f, inspectWindow))
	scan.Buffer(make([]byte, 4096), maxLine)
	for scan.Scan() {
		var r codexRecord
		if json.Unmarshal(scan.Bytes(), &r) != nil {
			// A truncated trailing record is normal while an Agent is writing;
			// unsupported records are skipped by later tickets' adapters.
			continue
		}
		if r.Type == "session_meta" {
			var meta struct {
				ID, CWD string
				Source  json.RawMessage `json:"source"`
			}
			if json.Unmarshal(r.Payload, &meta) != nil {
				continue
			}
			if strings.Contains(strings.ToLower(string(meta.Source)), "subagent") {
				// Sub-agent transcripts are internal and excluded from the catalog.
				return Session{}, nil
			}
			if meta.ID != "" {
				s.ID = meta.ID
			}
			if meta.CWD != "" {
				s.CWD = meta.CWD
			}
		}
		if s.Title == "" {
			if text, ok := codexUserText(r); ok && genuinePrompt(text) {
				s.Title = shortText(text, 90)
			}
		}
	}
	if s.ID == "" {
		return s, fmt.Errorf("缺少原生会话 ID，未纳入目录")
	}
	s.Key = Key(s.Agent, s.ID)
	if s.CWD == "" {
		s.Project = "未知工作目录"
	} else {
		// Group by the complete native working directory. Full paths stay
		// distinguishable instead of colliding on a shared basename.
		s.Project = s.CWD
	}
	if s.Title == "" {
		s.Title = "未命名会话"
	}
	return s, nil
}

type codexRecord struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// codexUserText extracts the text of a genuine user message from a Codex
// response_item record.
func codexUserText(r codexRecord) (string, bool) {
	if r.Type != "response_item" {
		return "", false
	}
	var item struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(r.Payload, &item) != nil || item.Type != "message" || item.Role != "user" {
		return "", false
	}
	var plain string
	if json.Unmarshal(item.Content, &plain) == nil {
		return plain, plain != ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(item.Content, &blocks) != nil {
		return "", false
	}
	var parts []string
	for _, block := range blocks {
		if (block.Type == "input_text" || block.Type == "text") && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}

// genuinePrompt filters out the synthetic context Codex records as user turns.
func genuinePrompt(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, prefix := range []string{
		"<environment_context>", "<permissions", "<user_instructions>", "<system",
		"# AGENTS.md", "This session is being continued", "You are ",
		"<local-command", "<command-name>", "<task-notification>",
	} {
		if strings.HasPrefix(s, prefix) {
			return false
		}
	}
	return true
}

func shortText(s string, n int) string {
	runes := []rune(strings.Join(strings.Fields(s), " "))
	if len(runes) > n {
		return string(runes[:n]) + "…"
	}
	return string(runes)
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
