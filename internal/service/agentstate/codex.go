package agentstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/native"
)

const (
	CodexAgent         = "codex"
	CodexMinCLIVersion = "0.163.0"
	CodexMaxCLIVersion = "0.167.0"
)

// ErrCodexDependency blocks incomplete or unsupported native dependencies.
// A missing prefix must never turn into a successful empty resume.
var ErrCodexDependency = errors.New("Codex 原生依赖缺失、不完整或尚未支持")

// codexAdapter packages one rollout and its complete history_base closure.
// Shared SQLite indexes, config.toml, auth.json and global history are excluded.
type codexAdapter struct{}

func (codexAdapter) Name() string { return CodexAgent }
func (codexAdapter) VersionRange() (Version, Version) {
	return mustParseVersion(CodexMinCLIVersion), mustParseVersion(CodexMaxCLIVersion)
}
func (codexAdapter) MainKind() string { return KindTranscript }
func (codexAdapter) FileKinds() map[string]bool {
	return map[string]bool{KindTranscript: true, KindHistoryBase: true}
}
func (codexAdapter) Transforms(kind string) bool {
	return kind == KindTranscript || kind == KindHistoryBase
}
func (codexAdapter) VersionArgs() []string { return []string{"--version"} }
func (codexAdapter) AuthArgs() []string    { return []string{"login", "status"} }
func (codexAdapter) ParseVersion(text string) (Version, bool) {
	text = strings.TrimSpace(text)
	// The CLI may print a helper-alias warning on stderr before its version.
	// Accept only an explicitly labelled version line amid such diagnostics.
	for _, line := range strings.Split(text, "\n") {
		if version, ok := strings.CutPrefix(strings.TrimSpace(line), "codex-cli "); ok {
			text = strings.TrimSpace(version)
			break
		}
	}
	v, ok := ParseVersion(text)
	// Pin observed desktop builds explicitly; arbitrary prerelease formats
	// are not inferred to be compatible from the numeric prefix.
	pinned := text == "0.163.0-alpha.11" || text == "0.166.0-alpha.5.1"
	return v, ok && (v.String() == text || pinned)
}
func (codexAdapter) ParseAuth(text string) (AuthStatus, error) {
	// API-key status can contain a masked key. Never copy probe output into
	// the report, even on an unfamiliar response.
	switch text = strings.TrimSpace(text); {
	case text == "Logged in using ChatGPT":
		return AuthStatus{Ready: true, Method: "chatgpt"}, nil
	case text == "Logged in using an API key" || strings.HasPrefix(text, "Logged in using an API key - "):
		return AuthStatus{Ready: true, Method: "api_key"}, nil
	default:
		return AuthStatus{Detail: "无法确认 Codex 登录状态，请在目标设备运行 codex login"}, nil
	}
}
func (codexAdapter) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录", ErrProbeFailed)
	}
	return filepath.Join(home, ".codex"), nil
}
func (codexAdapter) ProbeEnv(base []string, home string) []string {
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "CODEX_HOME") {
			out = append(out, entry)
		}
	}
	return append(out, "CODEX_HOME="+home)
}

// Codex locates rollouts by the UUID suffix in their filenames. Require its
// native dated layout instead of accepting arbitrary JSONL files under home.
func validCodexPath(logical, id string) bool {
	threadID, _, _, ok := codexPathIdentity(logical)
	return ok && threadID == id
}

func (codexAdapter) Layout(s model.Session) (Layout, error) {
	if s.Agent != CodexAgent {
		return Layout{}, fmt.Errorf("%w：%s", ErrUnsupportedAgent, s.Agent)
	}
	if !native.ValidSessionID(s.ID) {
		return Layout{}, manifestError("Codex 会话 ID 不是 UUID")
	}
	if s.Home == "" || s.File == "" {
		return Layout{}, manifestError("会话缺少原生 home 或文件路径")
	}
	s.Home = filepath.Clean(s.Home)
	s.File = filepath.Clean(s.File)
	rel, err := filepath.Rel(s.Home, s.File)
	if err != nil || !validCodexPath(filepath.ToSlash(rel), s.ID) {
		return Layout{}, fmt.Errorf("%w：Codex 主记录不在原生 sessions 日期目录下", ErrUnsafePath)
	}
	// Check every component, including sessions/ and the home itself.
	for p := s.File; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return Layout{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 || (p == s.File && !info.Mode().IsRegular()) || (p != s.File && !info.IsDir()) {
			return Layout{}, fmt.Errorf("%w：%s 不是普通原生路径", ErrUnsafePath, p)
		}
		if p == s.Home {
			break
		}
		if parent := filepath.Dir(p); parent == p {
			return Layout{}, ErrUnsafePath
		}
	}
	return Layout{Home: s.Home, MainFile: s.File, SessionID: s.ID}, nil
}
func (codexAdapter) Collect(l Layout) ([]SourceFile, []string, error) {
	files, err := collectCodexChain(l)
	return files, nil, err
}

type codexEnvelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
	Ordinal *uint64         `json:"ordinal"`
}
type codexMeta struct {
	ID             string          `json:"id"`
	CWD            string          `json:"cwd"`
	Version        string          `json:"cli_version"`
	HistoryMode    string          `json:"history_mode"`
	HistoryBase    json.RawMessage `json:"history_base"`
	Source         json.RawMessage `json:"source"`
	AgentPath      string          `json:"agent_path"`
	ParentThreadID string          `json:"parent_thread_id"`
	AttachedThread bool            `json:"attached_thread"`
}

func (codexAdapter) RecordInfo(data []byte) (RecordInfo, error) {
	var r codexEnvelope
	if err := json.Unmarshal(data, &r); err != nil {
		return RecordInfo{}, err
	}
	switch r.Type {
	case "session_meta":
		var m codexMeta
		if err := json.Unmarshal(r.Payload, &m); err != nil {
			return RecordInfo{}, err
		}
		return RecordInfo{SessionID: m.ID, CWD: m.CWD, Version: m.Version}, nil
	case "turn_context":
		var p struct {
			CWD string `json:"cwd"`
		}
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			return RecordInfo{}, err
		}
		return RecordInfo{CWD: p.CWD}, nil
	}
	return RecordInfo{}, nil
}
func (a codexAdapter) SourceCWD(_ map[string]Scan, l Layout, sourceOS string) (string, error) {
	f, err := os.Open(l.MainFile)
	if err != nil {
		return "", err
	}
	defer f.Close()
	meta, _, err := processCodexRollout(context.Background(), io.Discard, f, RewriteOptions{SessionID: l.SessionID, SourceOS: sourceOS})
	return meta.CWD, err
}
func (codexAdapter) EncodeData(_ context.Context, _ model.Session, l Layout, files []SourceFile) (json.RawMessage, error) {
	return encodeCodexPackage(l, files)
}
func (codexAdapter) ValidateData(raw json.RawMessage) error {
	_, err := decodeCodexPackage(raw)
	return err
}

func (a codexAdapter) ValidateTarget(m Manifest, target Target) error {
	return validateCodexTarget(m, target)
}
func (codexAdapter) ValidateManifest(m Manifest) error {
	if m.SourceProjectDir != "" {
		return manifestError("Codex 不使用源项目目录编码")
	}
	return validateCodexManifest(m)
}
func (codexAdapter) ValidateFile(m Manifest, f File) error {
	return validateCodexFile(m, f)
}
func (codexAdapter) TargetRoot(home, _ string) (string, error) {
	return filepath.Join(home, "sessions"), nil
}
func (a codexAdapter) TargetRel(m Manifest, logical, _ string) (string, error) {
	return codexTargetRel(m, logical)
}
func (codexAdapter) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts RewriteOptions) (RewriteStats, error) {
	if opts.TargetCWD == "" {
		return RewriteStats{}, fmt.Errorf("%w：目标工作目录为空", ErrSessionMismatch)
	}
	_, stats, err := processCodexRollout(ctx, dst, src, opts)
	return stats, err
}
