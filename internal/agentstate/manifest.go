package agentstate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/sessions"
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

var FileKinds = map[string]bool{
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
	Workspace        *sessions.WorkspaceCheckpoint `json:"workspace,omitempty"`
	Format           string                        `json:"format"`
	Agent            string                        `json:"agent"`
	CLIVersion       string                        `json:"cliVersion"`
	NativeSessionID  string                        `json:"nativeSessionId"`
	SessionKey       string                        `json:"sessionKey"`
	SourceOS         string                        `json:"sourceOs"`
	SourceCWD        string                        `json:"sourceCwd"`
	SourceProjectDir string                        `json:"sourceProjectDir"`
	// AgentData is the Agent adapter's own payload: state the engine does not
	// interpret, such as Codex model settings. It is versioned by the adapter,
	// capped at maxAgentDataBytes and compacted before hashing.
	AgentData json.RawMessage `json:"agentData,omitempty"`
	Files     []File          `json:"files"`
	CreatedAt time.Time       `json:"createdAt"`
}

// ValidateManifest checks every invariant a restore relies on. It must run on
// bytes that crossed a process or machine boundary, so it treats the manifest
// as untrusted input.
func (e *Engine) ValidateManifest(m Manifest) error {
	if m.Format != ManifestFormat {
		return ManifestError("不支持的清单格式 %q", m.Format)
	}
	adapter, ok := e.For(m.Agent)
	if !ok {
		return fmt.Errorf("%w：Agent 为 %q", ErrUnsupportedAgent, m.Agent)
	}
	if !sessions.ValidSessionID(m.NativeSessionID) {
		return ManifestError("原生会话 ID 不是有效的 UUID：%s", m.NativeSessionID)
	}
	if m.SessionKey != sessions.Key(m.Agent, m.NativeSessionID) {
		return ManifestError("会话键与原生会话 ID 不匹配")
	}
	if !supportedOS[m.SourceOS] {
		return ManifestError("源操作系统为 %q", m.SourceOS)
	}
	if m.SourceCWD == "" {
		return ManifestError("缺少源工作目录")
	}
	if err := adapter.ValidateManifest(m); err != nil {
		return err
	}
	version, ok := ParseVersion(m.CLIVersion)
	if !ok {
		return ManifestError("无法解析 CLI 版本 %q", m.CLIVersion)
	}
	if !VersionInRange(adapter, version) {
		return fmt.Errorf("%w：%s", ErrCLIVersionUnsupported, m.CLIVersion)
	}
	if len(m.AgentData) > MaxAgentDataBytes {
		return ManifestError("agentData 超过 %d 字节上限", MaxAgentDataBytes)
	}
	if len(m.AgentData) > 0 && !json.Valid(m.AgentData) {
		return ManifestError("agentData 不是合法 JSON")
	}
	if err := adapter.ValidateData(m.AgentData); err != nil {
		return err
	}
	if len(m.Files) == 0 {
		return ManifestError("清单没有任何文件")
	}

	kinds := adapter.FileKinds()
	mainKind := adapter.MainKind()
	seen := make(map[string]bool, len(m.Files))
	mainFiles := 0
	for _, f := range m.Files {
		if err := ValidateLogicalPath(f.Path); err != nil {
			return err
		}
		if !kinds[f.Kind] {
			return ManifestError("未知的文件类型 %q", f.Kind)
		}
		if !validSHA256(f.SHA256) {
			return ManifestError("%s 的哈希无效", f.Path)
		}
		if seen[f.Path] {
			return ManifestError("重复的文件路径 %s", f.Path)
		}
		seen[f.Path] = true
		if err := adapter.ValidateFile(m, f); err != nil {
			return err
		}
		if f.Kind == mainKind {
			mainFiles++
		}
	}
	if mainFiles != 1 {
		return ManifestError("清单必须恰好包含一个主记录，实际 %d 个", mainFiles)
	}
	return nil
}

// cutProjectPrefix strips projects/<projectDir>/ from a logical path. Windows
// is case-insensitive, so a Windows manifest may spell that segment in any
// case; the session ID and companion path that follow stay exact.
func CutProjectPrefix(path, projectDir, sourceOS string) (string, bool) {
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

func ManifestError(format string, args ...any) error {
	return fmt.Errorf("%w：%s", ErrInvalidManifest, fmt.Sprintf(format, args...))
}

// validateLogicalPath rejects anything that could escape the Claude home or
// mean a different file on another platform.
func ValidateLogicalPath(path string) error {
	if path == "" {
		return ManifestError("文件路径为空")
	}
	if strings.ContainsAny(path, "\\\x00:") {
		return ManifestError("文件路径含非法字符：%s", path)
	}
	if strings.HasPrefix(path, "/") {
		return ManifestError("文件路径不能是绝对路径：%s", path)
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return ManifestError("文件路径含空段或相对段：%s", path)
		}
	}
	return nil
}

// MarshalManifest renders the canonical bytes used as the manifest's content
// address. Files are sorted, so a given manifest serializes identically no
// matter what order its files arrived in.
func (e *Engine) MarshalManifest(m Manifest) ([]byte, error) {
	if err := e.ValidateManifest(m); err != nil {
		return nil, err
	}
	sorted := m
	sorted.Files = append([]File(nil), m.Files...)
	if len(sorted.AgentData) > 0 {
		var compact bytes.Buffer
		if err := json.Compact(&compact, sorted.AgentData); err != nil {
			return nil, ManifestError("agentData 不是合法 JSON")
		}
		sorted.AgentData = compact.Bytes()
	}
	sort.Slice(sorted.Files, func(i, j int) bool { return sorted.Files[i].Path < sorted.Files[j].Path })
	data, err := json.MarshalIndent(sorted, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("无法序列化原生状态包清单：%w", err)
	}
	return append(data, '\n'), nil
}

// ReadManifest parses and validates manifest bytes from storage.
func (e *Engine) ReadManifest(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("%w：%v", ErrInvalidManifest, err)
	}
	if err := e.ValidateManifest(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}
