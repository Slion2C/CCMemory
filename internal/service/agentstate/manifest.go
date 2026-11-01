package agentstate

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/repository/local"
	"agentrepo/internal/repository/native"
)

// Upload kinds. They double as the Hub blob kind and must match
// ^[a-z0-9][a-z0-9-]{0,63}$.
const (
	KindTranscript         = "transcript"
	KindSubagentTranscript = "subagent-transcript"
	KindSubagentMeta       = "subagent-meta"
	KindToolResult         = "tool-result"
	KindCompanion          = "companion"
	KindManifest           = "session-manifest"
)

var fileKinds = map[string]bool{
	KindTranscript:         true,
	KindSubagentTranscript: true,
	KindSubagentMeta:       true,
	KindToolResult:         true,
	KindCompanion:          true,
}

var supportedOS = map[string]bool{"windows": true, "linux": true, "darwin": true}

// File is one native file in the package. Path is relative to the Claude home
// and always slash-separated, so the manifest is portable.
type File struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256"`
}

// Manifest is the explicit inventory of a native session package. It carries
// no credentials and no path outside the session's own project subtree.
type Manifest struct {
	Format           string    `json:"format"`
	Agent            string    `json:"agent"`
	CLIVersion       string    `json:"cliVersion"`
	NativeSessionID  string    `json:"nativeSessionId"`
	SessionKey       string    `json:"sessionKey"`
	SourceOS         string    `json:"sourceOs"`
	SourceCWD        string    `json:"sourceCwd"`
	SourceProjectDir string    `json:"sourceProjectDir"`
	Files            []File    `json:"files"`
	CreatedAt        time.Time `json:"createdAt"`
}

// ValidateManifest checks every invariant a restore relies on. It must run on
// bytes that crossed a process or machine boundary, so it treats the manifest
// as untrusted input.
func ValidateManifest(m Manifest) error {
	if m.Format != ManifestFormat {
		return manifestError("不支持的清单格式 %q", m.Format)
	}
	if m.Agent != Agent {
		return fmt.Errorf("%w：Agent 为 %q", ErrUnsupportedAgent, m.Agent)
	}
	if !native.ValidSessionID(m.NativeSessionID) {
		return manifestError("原生会话 ID 不是有效的 UUID：%s", m.NativeSessionID)
	}
	if m.SessionKey != local.Key(Agent, m.NativeSessionID) {
		return manifestError("会话键与原生会话 ID 不匹配")
	}
	if !supportedOS[m.SourceOS] {
		return manifestError("源操作系统为 %q", m.SourceOS)
	}
	if m.SourceCWD == "" {
		return manifestError("缺少源工作目录")
	}
	encoded := EncodeProjectDir(m.SourceCWD)
	if m.SourceProjectDir == "" {
		return manifestError("缺少源项目目录")
	}
	if m.SourceOS == "windows" {
		if !strings.EqualFold(m.SourceProjectDir, encoded) {
			return manifestError("源项目目录 %q 与工作目录编码 %q 不一致", m.SourceProjectDir, encoded)
		}
	} else if m.SourceProjectDir != encoded {
		return manifestError("源项目目录 %q 与工作目录编码 %q 不一致", m.SourceProjectDir, encoded)
	}
	version, ok := ParseVersion(m.CLIVersion)
	if !ok {
		return manifestError("无法解析 CLI 版本 %q", m.CLIVersion)
	}
	if !SupportedVersion(version) {
		return fmt.Errorf("%w：%s", ErrCLIVersionUnsupported, m.CLIVersion)
	}
	if len(m.Files) == 0 {
		return manifestError("清单没有任何文件")
	}

	seen := make(map[string]bool, len(m.Files))
	transcripts := 0
	for _, f := range m.Files {
		if err := validateLogicalPath(f.Path); err != nil {
			return err
		}
		if !fileKinds[f.Kind] {
			return manifestError("未知的文件类型 %q", f.Kind)
		}
		if !validSHA256(f.SHA256) {
			return manifestError("%s 的哈希无效", f.Path)
		}
		if seen[f.Path] {
			return manifestError("重复的文件路径 %s", f.Path)
		}
		seen[f.Path] = true

		rest, ok := cutProjectPrefix(f.Path, m.SourceProjectDir, m.SourceOS)
		if !ok {
			return manifestError("文件 %s 不在源项目目录下", f.Path)
		}
		if f.Kind == KindTranscript {
			transcripts++
			if rest != m.NativeSessionID+".jsonl" {
				return manifestError("主记录路径应为 %s，实际 %s", "projects/"+m.SourceProjectDir+"/"+m.NativeSessionID+".jsonl", f.Path)
			}
			continue
		}
		if !strings.HasPrefix(rest, m.NativeSessionID+"/") {
			return manifestError("伴随文件 %s 不在会话目录下", f.Path)
		}
	}
	if transcripts != 1 {
		return manifestError("清单必须恰好包含一个主记录，实际 %d 个", transcripts)
	}
	return nil
}

// cutProjectPrefix strips projects/<projectDir>/ from a logical path. Windows
// is case-insensitive, so a Windows manifest may spell that segment in any
// case; the session ID and companion path that follow stay exact.
func cutProjectPrefix(path, projectDir, sourceOS string) (string, bool) {
	prefix := "projects/" + projectDir + "/"
	if rest, ok := strings.CutPrefix(path, prefix); ok {
		return rest, true
	}
	if sourceOS != "windows" || len(path) < len(prefix) {
		return "", false
	}
	if !strings.EqualFold(path[:len(prefix)], prefix) {
		return "", false
	}
	return path[len(prefix):], true
}

func manifestError(format string, args ...any) error {
	return fmt.Errorf("%w：%s", ErrInvalidManifest, fmt.Sprintf(format, args...))
}

// validateLogicalPath rejects anything that could escape the Claude home or
// mean a different file on another platform.
func validateLogicalPath(path string) error {
	if path == "" {
		return manifestError("文件路径为空")
	}
	if strings.ContainsAny(path, "\\\x00:") {
		return manifestError("文件路径含非法字符：%s", path)
	}
	if strings.HasPrefix(path, "/") {
		return manifestError("文件路径不能是绝对路径：%s", path)
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return manifestError("文件路径含空段或相对段：%s", path)
		}
	}
	return nil
}

// MarshalManifest renders the canonical bytes used as the manifest's content
// address. Files are sorted, so a given manifest serializes identically no
// matter what order its files arrived in.
func MarshalManifest(m Manifest) ([]byte, error) {
	if err := ValidateManifest(m); err != nil {
		return nil, err
	}
	sorted := m
	sorted.Files = append([]File(nil), m.Files...)
	sort.Slice(sorted.Files, func(i, j int) bool { return sorted.Files[i].Path < sorted.Files[j].Path })
	data, err := json.MarshalIndent(sorted, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("无法序列化原生状态包清单：%w", err)
	}
	return append(data, '\n'), nil
}

// ReadManifest parses and validates manifest bytes from storage.
func ReadManifest(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("%w：%v", ErrInvalidManifest, err)
	}
	if err := ValidateManifest(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}
