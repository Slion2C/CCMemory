package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	command "agentrepo/internal/agents/command"
	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

const (
	// MinCLIVersion and MaxCLIVersion define the supported Grok CLI window for
	// native state export/restore.
	MinCLIVersion = "1.0.0"
	MaxCLIVersion = "2.0.0"
)

// State owns Grok's native layout under <home>/sessions/<encoded-cwd>/<id>/.
type State struct{}

var (
	_ agentstate.Adapter           = State{}
	_ agentstate.VersionProbeTimer = State{}
	_ agentstate.AuthProbeTimer    = State{}
	_ sessions.SessionIDValidator  = State{}
)

func (State) Name() string { return Agent }

func (State) VersionRange() (agentstate.Version, agentstate.Version) {
	return agentstate.MustParseVersion(MinCLIVersion), agentstate.MustParseVersion(MaxCLIVersion)
}

func (State) CLI() command.CLI { return CLI }

func (State) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if dir := os.Getenv("GROK_HOME"); dir != "" {
		return dir, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", agentstate.ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".grok"), nil
}

func (State) ProbeEnv(base []string, home string) []string {
	return command.Environment(CLI, home, base)
}

func (State) VersionArgs() []string { return []string{"--version"} }

func (State) AuthArgs() []string { return []string{"models"} }

func (State) VersionProbeTimeout() time.Duration { return 10 * time.Second }
func (State) AuthProbeTimeout() time.Duration    { return 15 * time.Second }

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	return agentstate.ParseVersion(text)
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	return ParseAuthStatus(text), nil
}

// ParseAuthStatus inspects `grok models` output.
func ParseAuthStatus(text string) agentstate.AuthStatus {
	if strings.Contains(text, "You are not authenticated") {
		return agentstate.AuthStatus{Detail: "Grok CLI 未登录，请先运行 grok login 或配置 XAI_API_KEY"}
	}
	if strings.Contains(text, "Available models:") || strings.Contains(text, "Default model:") {
		return agentstate.AuthStatus{Ready: true, Method: Agent}
	}
	return agentstate.AuthStatus{Detail: "无法确认 Grok CLI 登录状态"}
}

func (State) ValidSessionID(id string) bool { return ValidSessionID(id) }

func (State) Layout(s sessions.Session) (agentstate.Layout, error) {
	if s.Agent != Agent {
		return agentstate.Layout{}, fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, s.Agent)
	}
	if !ValidSessionID(s.ID) {
		return agentstate.Layout{}, agentstate.ManifestError("Grok 会话 ID 格式无效：%s", s.ID)
	}
	if s.Home == "" || s.File == "" {
		return agentstate.Layout{}, agentstate.ManifestError("会话缺少原生 home 或文件路径")
	}
	s.Home = filepath.Clean(s.Home)
	s.File = filepath.Clean(s.File)
	rel, err := filepath.Rel(SessionRoot(s.Home), s.File)
	if err != nil {
		return agentstate.Layout{}, fmt.Errorf("%w：Grok 主记录不在原生 sessions 根目录下", agentstate.ErrUnsafePath)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 || parts[1] != s.ID || parts[2] != updatesFileName {
		return agentstate.Layout{}, fmt.Errorf("%w：Grok 主记录路径 %s 不是 <编码目录>/<会话ID>/updates.jsonl", agentstate.ErrUnsafePath, filepath.ToSlash(rel))
	}
	if err := checkPlainPath(s.Home, s.File); err != nil {
		return agentstate.Layout{}, err
	}
	return agentstate.Layout{
		Home:       s.Home,
		MainFile:   s.File,
		SessionID:  s.ID,
		ProjectDir: parts[0],
	}, nil
}

func checkPlainPath(home, file string) error {
	for p := file; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (p == file && !info.Mode().IsRegular()) || (p != file && !info.IsDir()) {
			return fmt.Errorf("%w：%s 不是普通原生路径", agentstate.ErrUnsafePath, p)
		}
		if p == home {
			return nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return agentstate.ErrUnsafePath
		}
	}
}

func (State) Collect(layout agentstate.Layout) ([]agentstate.SourceFile, []string, error) {
	info, err := os.Lstat(layout.MainFile)
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取 Grok 主记录：%w", err)
	}
	logical, err := filepath.Rel(layout.Home, layout.MainFile)
	if err != nil {
		return nil, nil, err
	}
	files := []agentstate.SourceFile{{
		NativePath: layout.MainFile,
		Logical:    filepath.ToSlash(logical),
		Kind:       agentstate.KindTranscript,
		Size:       info.Size(),
		ModTime:    info.ModTime(),
	}}
	sumPath := filepath.Join(filepath.Dir(layout.MainFile), summaryFileName)
	if sumInfo, sumErr := os.Lstat(sumPath); sumErr == nil && sumInfo.Mode()&os.ModeSymlink == 0 && sumInfo.Mode().IsRegular() {
		if sumRel, relErr := filepath.Rel(layout.Home, sumPath); relErr == nil {
			files = append(files, agentstate.SourceFile{
				NativePath: sumPath,
				Logical:    filepath.ToSlash(sumRel),
				Kind:       agentstate.KindCompanion,
				Size:       sumInfo.Size(),
				ModTime:    sumInfo.ModTime(),
			})
		}
	}
	return files, nil, nil
}

func (State) MainKind() string { return agentstate.KindTranscript }

func (State) RecordInfo(payload []byte) (agentstate.RecordInfo, error) {
	var sum Summary
	if err := json.Unmarshal(payload, &sum); err == nil && (sum.resolvedID() != "" || sum.resolvedCWD() != "") {
		return agentstate.RecordInfo{SessionID: sum.resolvedID(), CWD: sum.resolvedCWD(), Version: MinCLIVersion}, nil
	}
	// The update stream carries no CLI version, and summary.json is a
	// pretty-printed multi-line document that the engine's line scanner cannot
	// read as one record. Report the supported floor for every recognized
	// update, as the Pi adapter does; the Runner's launch probe still enforces
	// the real CLI version window.
	if _, u, ok := parseUpdatePayload(payload); ok {
		return agentstate.RecordInfo{CWD: u.CWD, Version: MinCLIVersion}, nil
	}
	return agentstate.RecordInfo{}, nil
}

func (State) SourceCWD(scans map[string]agentstate.Scan, layout agentstate.Layout, _ string) (string, error) {
	for _, scan := range scans {
		for cwd := range scan.CWDs {
			if strings.TrimSpace(cwd) != "" {
				return cwd, nil
			}
		}
	}
	sumPath := filepath.Join(filepath.Dir(layout.MainFile), summaryFileName)
	if sum, err := ReadSummary(sumPath); err == nil {
		if cwd := sum.resolvedCWD(); cwd != "" {
			return cwd, nil
		}
	}
	if cwd := readGroupCWD(filepath.Dir(filepath.Dir(layout.MainFile))); cwd != "" {
		return cwd, nil
	}
	return "", fmt.Errorf("%w：Grok 会话没有记录的 cwd", agentstate.ErrSessionMismatch)
}

func (State) EncodeData(context.Context, sessions.Session, agentstate.Layout, []agentstate.SourceFile) (json.RawMessage, error) {
	return nil, nil
}

func (State) ValidateManifest(m agentstate.Manifest) error {
	if m.Agent != Agent {
		return fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, m.Agent)
	}
	if !ValidSessionID(m.NativeSessionID) {
		return agentstate.ManifestError("Grok 原生会话 ID 格式无效：%s", m.NativeSessionID)
	}
	if m.SourceCWD == "" {
		return agentstate.ManifestError("缺少源工作目录")
	}
	if len(m.Files) == 0 {
		return agentstate.ManifestError("Grok 状态包至少需要 1 个会话文件")
	}
	for _, f := range m.Files {
		if err := (State{}).ValidateFile(m, f); err != nil {
			return err
		}
	}
	return nil
}

func (State) ValidateFile(m agentstate.Manifest, f agentstate.File) error {
	if f.Kind != agentstate.KindTranscript && f.Kind != agentstate.KindCompanion {
		return agentstate.ManifestError("Grok 文件类型 %q 不受支持", f.Kind)
	}
	prefix := "sessions/" + m.SourceProjectDir + "/" + m.NativeSessionID + "/"
	if !strings.HasPrefix(f.Path, prefix) {
		return agentstate.ManifestError("Grok 会话文件 %s 不在源会话目录 %s 下", f.Path, prefix)
	}
	name := strings.TrimPrefix(f.Path, prefix)
	if name != updatesFileName && name != summaryFileName {
		return agentstate.ManifestError("Grok 会话文件名无效：%s", f.Path)
	}
	return nil
}

func (State) FileKinds() map[string]bool {
	return map[string]bool{agentstate.KindTranscript: true, agentstate.KindCompanion: true}
}

func (State) ValidateData(json.RawMessage) error { return nil }

func (State) ValidateTarget(agentstate.Manifest, agentstate.Target) error { return nil }

func (State) TargetRoot(home, targetCWD string) (string, error) {
	if strings.TrimSpace(targetCWD) == "" {
		return "", fmt.Errorf("%w：目标工作目录为空", agentstate.ErrTargetCWDMissing)
	}
	return SessionDir(home, targetCWD), nil
}

func (State) TargetRel(m agentstate.Manifest, logical, targetCWD string) (string, error) {
	prefix := "sessions/" + m.SourceProjectDir + "/" + m.NativeSessionID + "/"
	if !strings.HasPrefix(logical, prefix) {
		return "", agentstate.ManifestError("Grok 文件 %s 不在源会话目录下", logical)
	}
	name := strings.TrimPrefix(logical, prefix)
	return "sessions/" + EncodeSessionDir(targetCWD) + "/" + m.NativeSessionID + "/" + name, nil
}

func (State) Transforms(kind string) bool {
	return kind == agentstate.KindTranscript || kind == agentstate.KindCompanion
}

func (State) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	return RewriteState(ctx, dst, src, opts)
}

func (State) Dependencies(_ agentstate.Layout, _ []agentstate.SourceFile) []agentstate.Dependency {
	return []agentstate.Dependency{
		{
			Name:   "session-file",
			Status: agentstate.DependencyVerified,
			Reason: "Grok 会话 updates.jsonl 已采集并通过目录布局校验",
		},
		{
			Name:   "grok-config",
			Status: agentstate.DependencyPartial,
			Reason: "auth.json / config.toml / mcp_credentials.json 未打包，恢复后是否沿用目标设备登录态未证明",
		},
	}
}
