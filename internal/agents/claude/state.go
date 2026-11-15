package claude

import (
	command "agentrepo/internal/agents/command"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

// State owns the Claude Code native layout: one JSONL transcript below
// projects/<encoded-cwd>/, plus a session directory of companion files. Every
// path it emits is relative to the Claude home and slash-separated.
type State struct{}

func (State) Name() string { return Agent }

func (State) VersionRange() (agentstate.Version, agentstate.Version) {
	return agentstate.MustParseVersion(MinCLIVersion), agentstate.MustParseVersion(MaxCLIVersion)
}

// CLI returns the executable descriptor used by readiness probes.
func (State) CLI() command.CLI { return CLI }

func (State) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", agentstate.ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".claude"), nil
}

func (State) ProbeEnv(base []string, home string) []string {
	return withConfigDir(base, home)
}

func (State) VersionArgs() []string { return []string{"--version"} }

func (State) AuthArgs() []string { return []string{"auth", "status"} }

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	return agentstate.ParseVersion(text)
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	var status struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if err := json.Unmarshal([]byte(text), &status); err != nil {
		return agentstate.AuthStatus{Detail: "登录状态输出不是合法 JSON"}, nil
	}
	switch {
	case status.LoggedIn == nil:
		return agentstate.AuthStatus{Detail: "登录状态缺少 loggedIn 字段"}, nil
	case !*status.LoggedIn:
		return agentstate.AuthStatus{Detail: "Claude Code 未登录，请先运行 claude auth login"}, nil
	default:
		return agentstate.AuthStatus{Ready: true, Method: status.AuthMethod}, nil
	}
}

func (State) Layout(session sessions.Session) (agentstate.Layout, error) {
	var layout agentstate.Layout
	if session.Agent != Agent {
		return layout, fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, session.Agent)
	}
	if !sessions.ValidSessionID(session.ID) {
		return layout, agentstate.ManifestError("原生会话 ID 不是有效的 UUID：%s", session.ID)
	}
	if session.Home == "" || session.File == "" {
		return layout, agentstate.ManifestError("会话缺少原生 home 或文件路径")
	}
	adapter := Transcript{}
	rel, err := filepath.Rel(adapter.RootDir(session.Home), session.File)
	if err != nil {
		return layout, fmt.Errorf("%w：主记录不在 Claude 项目根目录下", agentstate.ErrUnsafePath)
	}
	rel = filepath.ToSlash(rel)
	parts := strings.Split(rel, "/")
	if !adapter.Match(rel) || len(parts) != 2 || parts[1] != session.ID+".jsonl" {
		return layout, fmt.Errorf("%w：主记录路径 %s 不是 <项目目录>/<%s>.jsonl", agentstate.ErrUnsafePath, rel, session.ID)
	}
	info, err := os.Lstat(session.File)
	if err != nil {
		return layout, fmt.Errorf("无法读取主记录：%w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return layout, fmt.Errorf("%w：主记录不是普通文件：%s", agentstate.ErrUnsafePath, session.File)
	}
	return agentstate.Layout{
		Home:       session.Home,
		MainFile:   session.File,
		SessionID:  session.ID,
		ProjectDir: parts[0],
		SessionDir: filepath.Join(filepath.Dir(session.File), session.ID),
	}, nil
}

func (State) Collect(layout agentstate.Layout) ([]agentstate.SourceFile, []string, error) {
	info, err := os.Lstat(layout.MainFile)
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取主记录：%w", err)
	}
	files := []agentstate.SourceFile{{
		NativePath: layout.MainFile,
		Logical:    "projects/" + layout.ProjectDir + "/" + layout.SessionID + ".jsonl",
		Kind:       agentstate.KindTranscript,
		Size:       info.Size(),
		ModTime:    info.ModTime(),
	}}
	companions, skipped, err := collectCompanions(layout.SessionDir, layout.ProjectDir, layout.SessionID)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range companions {
		if f.Kind != agentstate.KindSubagentMeta {
			continue
		}
		data, err := os.ReadFile(f.NativePath)
		if err != nil {
			return nil, nil, fmt.Errorf("无法读取伴随元数据 %s：%w", filepath.Base(f.NativePath), err)
		}
		if !json.Valid(data) {
			return nil, nil, fmt.Errorf("伴随元数据 %s 不是合法 JSON", filepath.Base(f.NativePath))
		}
	}
	return append(files, companions...), skipped, nil
}

func (State) MainKind() string { return agentstate.KindTranscript }

func (State) RecordInfo(payload []byte) (agentstate.RecordInfo, error) {
	var record struct {
		SessionID string `json:"sessionId"`
		CWD       string `json:"cwd"`
		Version   string `json:"version"`
	}
	if err := json.Unmarshal(payload, &record); err != nil {
		return agentstate.RecordInfo{}, err
	}
	return agentstate.RecordInfo{SessionID: record.SessionID, CWD: record.CWD, Version: record.Version}, nil
}

func (State) SourceCWD(scans map[string]agentstate.Scan, layout agentstate.Layout, sourceOS string) (string, error) {
	if err := auditSessionAttachments(layout); err != nil {
		return "", err
	}
	return chooseSourceCWD(scans, layout.ProjectDir, sourceOS)
}

func (State) EncodeData(context.Context, sessions.Session, agentstate.Layout, []agentstate.SourceFile) (json.RawMessage, error) {
	return nil, nil
}

func (State) ValidateManifest(m agentstate.Manifest) error {
	encoded := EncodeProjectDir(m.SourceCWD)
	if m.SourceProjectDir == "" {
		return agentstate.ManifestError("缺少源项目目录")
	}
	if m.SourceOS == "windows" {
		if !strings.EqualFold(m.SourceProjectDir, encoded) {
			return agentstate.ManifestError("源项目目录 %q 与工作目录编码 %q 不一致", m.SourceProjectDir, encoded)
		}
	} else if m.SourceProjectDir != encoded {
		return agentstate.ManifestError("源项目目录 %q 与工作目录编码 %q 不一致", m.SourceProjectDir, encoded)
	}
	return nil
}

func (State) ValidateFile(m agentstate.Manifest, f agentstate.File) error {
	rest, ok := agentstate.CutProjectPrefix(f.Path, m.SourceProjectDir, m.SourceOS)
	if !ok {
		return agentstate.ManifestError("文件 %s 不在源项目目录下", f.Path)
	}
	if f.Kind == agentstate.KindTranscript {
		if rest != m.NativeSessionID+".jsonl" {
			return agentstate.ManifestError("主记录路径应为 %s，实际 %s",
				"projects/"+m.SourceProjectDir+"/"+m.NativeSessionID+".jsonl", f.Path)
		}
		return nil
	}
	if !strings.HasPrefix(rest, m.NativeSessionID+"/") {
		return agentstate.ManifestError("伴随文件 %s 不在会话目录下", f.Path)
	}
	return nil
}

func (State) FileKinds() map[string]bool { return agentstate.FileKinds }

func (State) ValidateData(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	return agentstate.ManifestError("claude 清单不应包含 agentData")
}

func (State) ValidateTarget(agentstate.Manifest, agentstate.Target) error { return nil }

func (State) TargetRoot(home, targetCWD string) (string, error) {
	if targetCWD == "" {
		return "", fmt.Errorf("%w：目标工作目录为空", agentstate.ErrTargetCWDMissing)
	}
	return filepath.Join(home, "projects", EncodeProjectDir(targetCWD)), nil
}

func (State) TargetRel(m agentstate.Manifest, logical, targetCWD string) (string, error) {
	rest, ok := agentstate.CutProjectPrefix(logical, m.SourceProjectDir, m.SourceOS)
	if !ok || rest == "" {
		return "", agentstate.ManifestError("文件 %s 不在项目目录下", logical)
	}
	return "projects/" + EncodeProjectDir(targetCWD) + "/" + rest, nil
}

func (State) Transforms(kind string) bool { return agentstate.IsTranscriptKind(kind) }

func (State) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	return RewriteTranscript(ctx, src, dst, opts)
}

// Locked native-format compatibility; changing these requires the ADR probe.
const (
	Agent         = "claude"
	MinCLIVersion = "2.1.296"
	MaxCLIVersion = "2.2.0"
)

func withConfigDir(base []string, home string) []string {
	const key = "CLAUDE_CONFIG_DIR"
	out := make([]string, 0, len(base)+1)
	for _, value := range base {
		name, _, _ := strings.Cut(value, "=")
		if strings.EqualFold(name, key) {
			continue
		}
		out = append(out, value)
	}
	return append(out, key+"="+home)
}
