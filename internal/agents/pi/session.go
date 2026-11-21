package pi

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"agentrepo/internal/platform/safefs"
)

const (
	sessionsDirName = "sessions"
	maxHeaderBytes  = 1 << 20
)

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)

// ValidSessionID reports whether id matches Pi's session identifier rules:
// alphanumeric plus '.', '_' and '-', starting and ending alphanumeric.
func ValidSessionID(id string) bool {
	return id != "" && !strings.Contains(id, "..") && sessionIDPattern.MatchString(id)
}

// NewSessionID returns a fresh UUIDv4 Pi accepts through --session-id.
func NewSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("无法生成 Pi 会话 ID：%w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
	if !ValidSessionID(id) {
		return "", fmt.Errorf("生成的 Pi 会话 ID 无效：%q", id)
	}
	return id, nil
}

// SessionRoot returns the native sessions directory under home.
func SessionRoot(home string) string { return filepath.Join(home, sessionsDirName) }

// EncodeSessionDir mirrors Pi's session directory name: resolve the cwd to an
// absolute path, strip one leading separator, replace '/', '\\' and ':' with
// '-', and wrap the result in '--'.
func EncodeSessionDir(cwd string) string {
	if cwd == "" {
		return ""
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	cwd = filepath.Clean(cwd)
	if len(cwd) > 0 && (cwd[0] == '/' || cwd[0] == '\\') {
		cwd = cwd[1:]
	}
	replacer := strings.NewReplacer("/", "-", `\`, "-", ":", "-")
	return "--" + replacer.Replace(cwd) + "--"
}

// SessionDir returns the native directory Pi stores sessions for cwd under.
func SessionDir(home, cwd string) string {
	return filepath.Join(SessionRoot(home), EncodeSessionDir(cwd))
}

// Header is the first line of a Pi session file.
type Header struct {
	Type          string `json:"type"`
	Version       int    `json:"version,omitempty"`
	ID            string `json:"id"`
	Timestamp     string `json:"timestamp,omitempty"`
	CWD           string `json:"cwd"`
	ParentSession string `json:"parentSession,omitempty"`
}

// ReadHeader reads the session header from path without loading the rest of
// the transcript. A missing or oversized header is an error.
func ReadHeader(path string) (Header, error) {
	clean, err := safefs.PlainAbsolutePath(path, true)
	if err != nil {
		return Header{}, err
	}
	file, err := os.Open(clean)
	if err != nil {
		return Header{}, err
	}
	defer file.Close()

	reader := bufio.NewReaderSize(io.LimitReader(file, maxHeaderBytes), 64<<10)
	line, err := reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return Header{}, err
	}
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return Header{}, errors.New("Pi 会话缺少头部记录")
	}
	var header Header
	if err := json.Unmarshal([]byte(trimmed), &header); err != nil {
		return Header{}, fmt.Errorf("Pi 会话头部不是合法 JSON：%w", err)
	}
	if header.Type != "session" || header.ID == "" {
		return Header{}, errors.New("Pi 会话头部不是 session 记录")
	}
	if !ValidSessionID(header.ID) {
		return Header{}, fmt.Errorf("Pi 会话头部 ID 无效：%q", header.ID)
	}
	if header.CWD == "" {
		return Header{}, errors.New("Pi 会话头部缺少 cwd")
	}
	return header, nil
}

// FindSessionFile locates a session file by exact native ID below home. Pi's
// default file name embeds the ID, but the header is authoritative because a
// user may rename the file; only a matching header proves the identity.
func FindSessionFile(home, id string) (string, error) {
	if !ValidSessionID(id) {
		return "", fmt.Errorf("无效的 Pi 会话 ID：%q", id)
	}
	root := SessionRoot(home)
	var matches []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || !strings.EqualFold(filepath.Ext(path), ".jsonl") {
			return nil
		}
		header, headerErr := ReadHeader(path)
		if headerErr != nil || header.ID != id {
			return nil
		}
		matches = append(matches, path)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("找不到 Pi 会话 %s 的原生文件", id)
	}
	if err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("找不到 Pi 会话 %s 的原生文件", id)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("找到多个头部 ID 为 %s 的 Pi 会话文件，拒绝猜测", id)
	}
}

// LogicalPath returns the manifest logical path of one session file below home.
func LogicalPath(home, path string) (string, error) {
	rel, err := filepath.Rel(SessionRoot(home), path)
	if err != nil {
		return "", err
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "--") || !strings.HasSuffix(parts[0], "--") {
		return "", fmt.Errorf("Pi 会话文件不在 sessions/<编码目录>/ 下：%s", filepath.ToSlash(rel))
	}
	return "sessions/" + parts[0] + "/" + parts[1], nil
}
