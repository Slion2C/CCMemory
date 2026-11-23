package codex

import (
	command "agentrepo/internal/agents/command"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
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
type State struct{}

func (State) Name() string { return CodexAgent }

func (State) VersionRange() (agentstate.Version, agentstate.Version) {
	return agentstate.MustParseVersion(CodexMinCLIVersion), agentstate.MustParseVersion(CodexMaxCLIVersion)
}

func (State) MainKind() string { return agentstate.KindTranscript }

func (State) FileKinds() map[string]bool {
	return map[string]bool{agentstate.KindTranscript: true, KindHistoryBase: true}
}

func (State) Transforms(kind string) bool {
	return kind == agentstate.KindTranscript || kind == KindHistoryBase
}

func (State) VersionArgs() []string { return []string{"--version"} }

func (State) AuthArgs() []string { return []string{"login", "status"} }

// knownCodexWriterVersions lists prerelease builds whose rollout format has been checked
// against a supported release. A prerelease is never inferred from its numeric prefix: the
// record format can change between alphas, so only exact versions listed here are accepted.
// Add an entry only after exporting a real session written by that build and seeing zero
// malformed records; remove it if a later export reports malformed records.
var knownCodexWriterVersions = map[string]bool{
	"0.163.0-alpha.10.2": true,
	"0.163.0-alpha.11":   true,
	"0.165.0-alpha.1.2":  true,
	"0.166.0-alpha.5.1":  true,
	"0.169.0":            true,
}

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	text = strings.TrimSpace(text)
	// The CLI may print a helper-alias warning on stderr before its version.
	// Accept only an explicitly labelled version line amid such diagnostics.
	for _, line := range strings.Split(text, "\n") {
		if version, ok := strings.CutPrefix(strings.TrimSpace(line), "codex-cli "); ok {
			text = strings.TrimSpace(version)
			break
		}
	}
	v, ok := agentstate.ParseVersion(text)
	return v, ok && (v.String() == text || knownCodexWriterVersions[text])
}

// AcceptWriterVersion lets manifest validation accept an exact build outside the
// numeric range. Only versions explicitly listed above qualify.
func (State) AcceptWriterVersion(raw string) bool {
	return knownCodexWriterVersions[strings.TrimSpace(raw)]
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	// API-key status can contain a masked key. Never copy probe output into
	// the report, even on an unfamiliar response.
	switch text = strings.TrimSpace(text); {
	case text == "Logged in using ChatGPT":
		return agentstate.AuthStatus{Ready: true, Method: "chatgpt"}, nil
	case text == "Logged in using an API key" || strings.HasPrefix(text, "Logged in using an API key - "):
		return agentstate.AuthStatus{Ready: true, Method: "api_key"}, nil
	default:
		return agentstate.AuthStatus{Detail: "无法确认 Codex 登录状态，请在目标设备运行 codex login"}, nil
	}
}

// CLI returns the executable descriptor used by readiness probes.
func (State) CLI() command.CLI { return CLI }

func (State) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录", agentstate.ErrProbeFailed)
	}
	return filepath.Join(home, ".codex"), nil
}

func (State) ProbeEnv(base []string, home string) []string {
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

func (State) Layout(s sessions.Session) (agentstate.Layout, error) {
	if s.Agent != CodexAgent {
		return agentstate.Layout{}, fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, s.Agent)
	}
	if !sessions.ValidSessionID(s.ID) {
		return agentstate.Layout{}, agentstate.ManifestError("Codex 会话 ID 不是 UUID")
	}
	if s.Home == "" || s.File == "" {
		return agentstate.Layout{}, agentstate.ManifestError("会话缺少原生 home 或文件路径")
	}
	s.Home = filepath.Clean(s.Home)
	s.File = filepath.Clean(s.File)
	rel, err := filepath.Rel(s.Home, s.File)
	if err != nil || !validCodexPath(filepath.ToSlash(rel), s.ID) {
		return agentstate.Layout{}, fmt.Errorf("%w：Codex 主记录不在原生 sessions 日期目录下", agentstate.ErrUnsafePath)
	}
	// Check every component, including sessions/ and the home itself.
	for p := s.File; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return agentstate.Layout{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 || (p == s.File && !info.Mode().IsRegular()) || (p != s.File && !info.IsDir()) {
			return agentstate.Layout{}, fmt.Errorf("%w：%s 不是普通原生路径", agentstate.ErrUnsafePath, p)
		}
		if p == s.Home {
			break
		}
		if parent := filepath.Dir(p); parent == p {
			return agentstate.Layout{}, agentstate.ErrUnsafePath
		}
	}
	return agentstate.Layout{Home: s.Home, MainFile: s.File, SessionID: s.ID}, nil
}

func (State) Collect(l agentstate.Layout) ([]agentstate.SourceFile, []string, error) {
	files, err := collectCodexChain(l)
	return files, nil, err
}

type CodexEnvelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
	Ordinal *uint64         `json:"ordinal"`
}

type CodexMeta struct {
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

func (State) RecordInfo(data []byte) (agentstate.RecordInfo, error) {
	var r CodexEnvelope
	if err := json.Unmarshal(data, &r); err != nil {
		return agentstate.RecordInfo{}, err
	}
	switch r.Type {
	case "session_meta":
		var m CodexMeta
		if err := json.Unmarshal(r.Payload, &m); err != nil {
			return agentstate.RecordInfo{}, err
		}
		return agentstate.RecordInfo{SessionID: m.ID, CWD: m.CWD, Version: m.Version}, nil
	case "turn_context":
		var p struct {
			CWD string `json:"cwd"`
		}
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			return agentstate.RecordInfo{}, err
		}
		return agentstate.RecordInfo{CWD: p.CWD}, nil
	}
	return agentstate.RecordInfo{}, nil
}

func (a State) SourceCWD(_ map[string]agentstate.Scan, l agentstate.Layout, sourceOS string) (string, error) {
	f, err := os.Open(l.MainFile)
	if err != nil {
		return "", err
	}
	defer f.Close()
	meta, _, err := processCodexRollout(context.Background(), io.Discard, f, agentstate.RewriteOptions{SessionID: l.SessionID, SourceOS: sourceOS})
	return meta.CWD, err
}

func (State) EncodeData(_ context.Context, _ sessions.Session, l agentstate.Layout, files []agentstate.SourceFile) (json.RawMessage, error) {
	return encodeCodexPackage(l, files)
}

func (State) ValidateData(raw json.RawMessage) error {
	_, err := DecodeCodexPackage(raw)
	return err
}

func (a State) ValidateTarget(m agentstate.Manifest, target agentstate.Target) error {
	return validateCodexTarget(m, target)
}

func (State) ValidateManifest(m agentstate.Manifest) error {
	if m.SourceProjectDir != "" {
		return agentstate.ManifestError("Codex 不使用源项目目录编码")
	}
	return validateCodexManifest(m)
}

func (State) ValidateFile(m agentstate.Manifest, f agentstate.File) error {
	return validateCodexFile(m, f)
}

func (State) TargetRoot(home, _ string) (string, error) {
	return filepath.Join(home, "sessions"), nil
}

func (a State) TargetRel(m agentstate.Manifest, logical, _ string) (string, error) {
	return CodexTargetRel(m, logical)
}

func (State) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	if opts.TargetCWD == "" {
		return agentstate.RewriteStats{}, fmt.Errorf("%w：目标工作目录为空", agentstate.ErrSessionMismatch)
	}
	_, stats, err := processCodexRollout(ctx, dst, src, opts)
	return stats, err
}
