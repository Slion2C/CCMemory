package agentstate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/native"
)

// claudeAdapter owns the Claude Code native layout: one JSONL transcript below
// projects/<encoded-cwd>/, plus a session directory of companion files. Every
// path it emits is relative to the Claude home and slash-separated.
type claudeAdapter struct{}

func (claudeAdapter) Name() string { return Agent }

func (claudeAdapter) VersionRange() (Version, Version) {
	return minCLIVersion, maxCLIVersion
}

func (claudeAdapter) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".claude"), nil
}

func (claudeAdapter) ProbeEnv(base []string, home string) []string {
	return withClaudeConfigDir(base, home)
}

func (claudeAdapter) VersionArgs() []string { return []string{"--version"} }
func (claudeAdapter) AuthArgs() []string    { return []string{"auth", "status"} }

func (claudeAdapter) ParseVersion(text string) (Version, bool) { return ParseVersion(text) }

func (claudeAdapter) ParseAuth(text string) (AuthStatus, error) {
	var status struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if err := json.Unmarshal([]byte(text), &status); err != nil {
		return AuthStatus{Detail: "登录状态输出不是合法 JSON"}, nil
	}
	switch {
	case status.LoggedIn == nil:
		return AuthStatus{Detail: "登录状态缺少 loggedIn 字段"}, nil
	case !*status.LoggedIn:
		return AuthStatus{Detail: "Claude Code 未登录，请先运行 claude auth login"}, nil
	default:
		return AuthStatus{Ready: true, Method: status.AuthMethod}, nil
	}
}

func (claudeAdapter) Layout(session model.Session) (Layout, error) {
	var layout Layout
	if session.Agent != Agent {
		return layout, fmt.Errorf("%w：%s", ErrUnsupportedAgent, session.Agent)
	}
	if !native.ValidSessionID(session.ID) {
		return layout, manifestError("原生会话 ID 不是有效的 UUID：%s", session.ID)
	}
	if session.Home == "" || session.File == "" {
		return layout, manifestError("会话缺少原生 home 或文件路径")
	}
	adapter, ok := native.For(Agent)
	if !ok {
		return layout, fmt.Errorf("%w：%s", ErrUnsupportedAgent, Agent)
	}
	rel, err := filepath.Rel(adapter.RootDir(session.Home), session.File)
	if err != nil {
		return layout, fmt.Errorf("%w：主记录不在 Claude 项目根目录下", ErrUnsafePath)
	}
	rel = filepath.ToSlash(rel)
	parts := strings.Split(rel, "/")
	if !adapter.Match(rel) || len(parts) != 2 || parts[1] != session.ID+".jsonl" {
		return layout, fmt.Errorf("%w：主记录路径 %s 不是 <项目目录>/<%s>.jsonl", ErrUnsafePath, rel, session.ID)
	}
	info, err := os.Lstat(session.File)
	if err != nil {
		return layout, fmt.Errorf("无法读取主记录：%w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return layout, fmt.Errorf("%w：主记录不是普通文件：%s", ErrUnsafePath, session.File)
	}
	return Layout{
		Home:       session.Home,
		MainFile:   session.File,
		SessionID:  session.ID,
		ProjectDir: parts[0],
		SessionDir: filepath.Join(filepath.Dir(session.File), session.ID),
	}, nil
}

func (claudeAdapter) Collect(layout Layout) ([]SourceFile, []string, error) {
	info, err := os.Lstat(layout.MainFile)
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取主记录：%w", err)
	}
	files := []SourceFile{{
		NativePath: layout.MainFile,
		Logical:    "projects/" + layout.ProjectDir + "/" + layout.SessionID + ".jsonl",
		Kind:       KindTranscript,
		Size:       info.Size(),
		ModTime:    info.ModTime(),
	}}
	companions, skipped, err := collectCompanions(layout.SessionDir, layout.ProjectDir, layout.SessionID)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range companions {
		if f.Kind != KindSubagentMeta {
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

func (claudeAdapter) MainKind() string { return KindTranscript }

func (claudeAdapter) RecordInfo(payload []byte) (RecordInfo, error) {
	var record struct {
		SessionID string `json:"sessionId"`
		CWD       string `json:"cwd"`
		Version   string `json:"version"`
	}
	if err := json.Unmarshal(payload, &record); err != nil {
		return RecordInfo{}, err
	}
	return RecordInfo{SessionID: record.SessionID, CWD: record.CWD, Version: record.Version}, nil
}

func (claudeAdapter) SourceCWD(scans map[string]Scan, layout Layout, sourceOS string) (string, error) {
	return chooseSourceCWD(scans, layout.ProjectDir, sourceOS)
}

func (claudeAdapter) EncodeData(context.Context, model.Session, Layout, []SourceFile) (json.RawMessage, error) {
	return nil, nil
}

func (claudeAdapter) ValidateManifest(m Manifest) error {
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
	return nil
}

func (claudeAdapter) ValidateFile(m Manifest, f File) error {
	rest, ok := cutProjectPrefix(f.Path, m.SourceProjectDir, m.SourceOS)
	if !ok {
		return manifestError("文件 %s 不在源项目目录下", f.Path)
	}
	if f.Kind == KindTranscript {
		if rest != m.NativeSessionID+".jsonl" {
			return manifestError("主记录路径应为 %s，实际 %s",
				"projects/"+m.SourceProjectDir+"/"+m.NativeSessionID+".jsonl", f.Path)
		}
		return nil
	}
	if !strings.HasPrefix(rest, m.NativeSessionID+"/") {
		return manifestError("伴随文件 %s 不在会话目录下", f.Path)
	}
	return nil
}

func (claudeAdapter) FileKinds() map[string]bool { return fileKinds }

func (claudeAdapter) ValidateData(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	return manifestError("claude 清单不应包含 agentData")
}

func (claudeAdapter) ValidateTarget(Manifest, Target) error { return nil }

func (claudeAdapter) TargetRoot(home, targetCWD string) (string, error) {
	if targetCWD == "" {
		return "", fmt.Errorf("%w：目标工作目录为空", ErrTargetCWDMissing)
	}
	return filepath.Join(home, "projects", EncodeProjectDir(targetCWD)), nil
}

func (claudeAdapter) TargetRel(m Manifest, logical, targetCWD string) (string, error) {
	rest, ok := cutProjectPrefix(logical, m.SourceProjectDir, m.SourceOS)
	if !ok || rest == "" {
		return "", manifestError("文件 %s 不在项目目录下", logical)
	}
	return "projects/" + EncodeProjectDir(targetCWD) + "/" + rest, nil
}

func (claudeAdapter) Transforms(kind string) bool { return isTranscriptKind(kind) }

func (claudeAdapter) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts RewriteOptions) (RewriteStats, error) {
	return rewriteTranscript(ctx, src, dst, opts)
}
