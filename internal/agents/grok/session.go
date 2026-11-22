package grok

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"agentrepo/internal/platform/safefs"
)

const (
	sessionsDirName   = "sessions"
	updatesFileName   = "updates.jsonl"
	summaryFileName   = "summary.json"
	cwdMarkerFileName = ".cwd"
	maxSummaryBytes   = 2 << 20
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidSessionID reports whether id is a valid UUID accepted by Grok CLI.
func ValidSessionID(id string) bool {
	return uuidPattern.MatchString(id)
}

// NewSessionID returns a fresh UUIDv4 accepted by Grok CLI's -s/--session-id.
func NewSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("无法生成 Grok 会话 ID：%w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
	if !ValidSessionID(id) {
		return "", fmt.Errorf("生成的 Grok 会话 ID 无效：%q", id)
	}
	return id, nil
}

// SessionRoot returns the native sessions directory under home.
func SessionRoot(home string) string { return filepath.Join(home, sessionsDirName) }

// EncodeSessionDir mirrors Grok's workspace group directory naming: URL-encode
// the cleaned absolute path, or fall back to a bounded slug + hash when the
// encoded name exceeds 255 bytes.
func EncodeSessionDir(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	cwd = filepath.Clean(cwd)
	encoded := strings.ReplaceAll(url.PathEscape(cwd), ":", "%3A")
	if len(encoded) <= 255 {
		return encoded
	}
	sum := sha256.Sum256([]byte(cwd))
	hash := hex.EncodeToString(sum[:8])
	base := filepath.Base(cwd)
	var slug strings.Builder
	for i := 0; i < len(base) && slug.Len() < 48; i++ {
		c := base[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			slug.WriteByte(c)
		} else {
			slug.WriteByte('-')
		}
	}
	prefix := strings.Trim(slug.String(), "-")
	if prefix == "" {
		prefix = "workspace"
	}
	return prefix + "-" + hash
}

// SessionDir returns the native directory Grok stores sessions for cwd under.
func SessionDir(home, cwd string) string {
	return filepath.Join(SessionRoot(home), EncodeSessionDir(cwd))
}

// Summary mirrors Grok's summary.json index entry for one session.
type Summary struct {
	Info struct {
		ID  string `json:"id,omitempty"`
		CWD string `json:"cwd,omitempty"`
	} `json:"info,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	CWD             string `json:"cwd,omitempty"`
	Title           string `json:"title,omitempty"`
	GeneratedTitle  string `json:"generated_title,omitempty"`
	SessionSummary  string `json:"session_summary,omitempty"`
	TitleIsManual   bool   `json:"title_is_manual,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
	CurrentModelID  string `json:"current_model_id,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
}

func (s Summary) resolvedID() string {
	if s.Info.ID != "" {
		return s.Info.ID
	}
	return s.SessionID
}

func (s Summary) resolvedCWD() string {
	if s.Info.CWD != "" {
		return s.Info.CWD
	}
	return s.CWD
}

func (s Summary) resolvedTitle() string {
	for _, candidate := range []string{s.Title, s.GeneratedTitle, s.SessionSummary} {
		if t := strings.TrimSpace(candidate); t != "" {
			return t
		}
	}
	return ""
}

// ReadSummary reads summary.json from path without following symlinks.
func ReadSummary(path string) (Summary, error) {
	clean, err := safefs.PlainAbsolutePath(path, true)
	if err != nil {
		return Summary{}, err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return Summary{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return Summary{}, fmt.Errorf("%w：%s", safefs.ErrNotRegular, clean)
	}
	if info.Size() > maxSummaryBytes {
		return Summary{}, safefs.ErrObjectTooLarge
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return Summary{}, err
	}
	var sum Summary
	if err := json.Unmarshal(raw, &sum); err != nil {
		return Summary{}, err
	}
	return sum, nil
}

// FindSessionFile locates <home>/sessions/<group>/<sessionID>/updates.jsonl.
func FindSessionFile(home, sessionID string) (string, error) {
	if !ValidSessionID(sessionID) {
		return "", fmt.Errorf("无效的 Grok 会话 ID：%q", sessionID)
	}
	root := SessionRoot(home)
	groups, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("无法读取 Grok 会话目录：%w", err)
	}
	for _, g := range groups {
		if !g.IsDir() || g.Type()&os.ModeSymlink != 0 {
			continue
		}
		candidate := filepath.Join(root, g.Name(), sessionID, updatesFileName)
		info, statErr := os.Lstat(candidate)
		if statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("找不到 Grok 会话 %s：%w", sessionID, errors.New("not found"))
}

func readGroupCWD(groupDir string) string {
	raw, err := os.ReadFile(filepath.Join(groupDir, cwdMarkerFileName))
	if err == nil {
		if cwd := strings.TrimSpace(string(raw)); cwd != "" {
			return cwd
		}
	}
	base := filepath.Base(groupDir)
	if decoded, err := url.PathUnescape(base); err == nil && decoded != "" && decoded != base {
		return filepath.Clean(decoded)
	}
	return ""
}
