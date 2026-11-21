package pi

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
	// MinCLIVersion and MaxCLIVersion define the supported Pi CLI window for
	// native state export/restore (see ADR-0009 §1).
	MinCLIVersion = "1.0.0"
	MaxCLIVersion = "2.0.0"

	// DefaultAuthProvider is the provider checked by the readiness probe when
	// AGENTREPO_PI_AUTH_PROVIDER is unset. Pi itself picks the first configured
	// provider; Anthropic is the conventional first interactive login.
	DefaultAuthProvider = "anthropic"
)

// State owns Pi's native layout: one JSONL session per conversation below
// <home>/sessions/--<encoded-cwd>--/. Pi has no companion files.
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
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return dir, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", agentstate.ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".pi", "agent"), nil
}

func (State) ProbeEnv(base []string, home string) []string {
	return command.Environment(CLI, home, base)
}

func (State) VersionArgs() []string { return []string{"--version"} }

func (State) AuthArgs() []string {
	return []string{"auth", "check", "--provider", authProvider(), "--json"}
}

func authProvider() string {
	if provider := strings.TrimSpace(os.Getenv("AGENTREPO_PI_AUTH_PROVIDER")); provider != "" {
		return provider
	}
	return DefaultAuthProvider
}

// VersionProbeTimeout and AuthProbeTimeout cover Pi's Node startup; auth check
// may refresh an OAuth credential over the network but stays read-only.
func (State) VersionProbeTimeout() time.Duration { return 10 * time.Second }
func (State) AuthProbeTimeout() time.Duration    { return 20 * time.Second }

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	return agentstate.ParseVersion(text)
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	status, ok := ParseAuthStatus(text)
	if !ok {
		return agentstate.AuthStatus{Detail: "Pi 登录状态输出不是合法 JSON"}, nil
	}
	return status, nil
}

// ParseAuthStatus parses `pi auth check --json`. ok is false when the output is
// not the expected JSON object. It is exported so the handoff adapter can use
// the same classification while tolerating pi's non-zero not-ready exit code.
func ParseAuthStatus(text string) (agentstate.AuthStatus, bool) {
	var result struct {
		Status   string `json:"status"`
		Provider string `json:"provider"`
		AuthType string `json:"authType"`
		Reason   string `json:"reason"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &result); err != nil {
		return agentstate.AuthStatus{}, false
	}
	switch strings.ToLower(strings.TrimSpace(result.Status)) {
	case "ready":
		method := strings.TrimSpace(result.AuthType)
		if method == "" {
			method = strings.TrimSpace(result.Provider)
		}
		return agentstate.AuthStatus{Ready: true, Method: method}, true
	case "not_ready", "invalid":
		detail := strings.TrimSpace(result.Message)
		if detail == "" {
			detail = strings.TrimSpace(result.Reason)
		}
		if detail == "" {
			detail = "Pi 未配置可用凭据"
		}
		provider := strings.TrimSpace(result.Provider)
		if provider == "" {
			provider = authProvider()
		}
		return agentstate.AuthStatus{Detail: fmt.Sprintf("Pi 在 provider %s 上未就绪（%s），请先在 Pi 中登录", provider, detail)}, true
	default:
		return agentstate.AuthStatus{Detail: "Pi 登录状态缺少已知的 status 字段"}, true
	}
}

func (State) ValidSessionID(id string) bool { return ValidSessionID(id) }

func (State) Layout(s sessions.Session) (agentstate.Layout, error) {
	if s.Agent != Agent {
		return agentstate.Layout{}, fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, s.Agent)
	}
	if !ValidSessionID(s.ID) {
		return agentstate.Layout{}, agentstate.ManifestError("Pi 会话 ID 格式无效：%s", s.ID)
	}
	if s.Home == "" || s.File == "" {
		return agentstate.Layout{}, agentstate.ManifestError("会话缺少原生 home 或文件路径")
	}
	s.Home = filepath.Clean(s.Home)
	s.File = filepath.Clean(s.File)
	rel, err := filepath.Rel(SessionRoot(s.Home), s.File)
	if err != nil {
		return agentstate.Layout{}, fmt.Errorf("%w：Pi 主记录不在原生 sessions 根目录下", agentstate.ErrUnsafePath)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "--") || !strings.HasSuffix(parts[0], "--") ||
		!strings.EqualFold(filepath.Ext(parts[1]), ".jsonl") {
		return agentstate.Layout{}, fmt.Errorf("%w：Pi 主记录路径 %s 不是 <编码目录>/<会话>.jsonl", agentstate.ErrUnsafePath, filepath.ToSlash(rel))
	}
	if err := checkPlainPath(s.Home, s.File); err != nil {
		return agentstate.Layout{}, err
	}
	header, err := ReadHeader(s.File)
	if err != nil {
		return agentstate.Layout{}, fmt.Errorf("无法读取 Pi 会话头部：%w", err)
	}
	if header.ID != s.ID {
		return agentstate.Layout{}, fmt.Errorf("%w：Pi 会话头部 ID %s 与请求 %s 不一致", agentstate.ErrSessionMismatch, header.ID, s.ID)
	}
	return agentstate.Layout{
		Home:       s.Home,
		MainFile:   s.File,
		SessionID:  s.ID,
		ProjectDir: parts[0],
	}, nil
}

// checkPlainPath rejects symlinks and non-regular components from file up to
// home, matching the engine's no-link guarantee.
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
		return nil, nil, fmt.Errorf("无法读取 Pi 主记录：%w", err)
	}
	logical, err := LogicalPath(layout.Home, layout.MainFile)
	if err != nil {
		return nil, nil, err
	}
	return []agentstate.SourceFile{{
		NativePath: layout.MainFile,
		Logical:    logical,
		Kind:       agentstate.KindTranscript,
		Size:       info.Size(),
		ModTime:    info.ModTime(),
	}}, nil, nil
}

func (State) MainKind() string { return agentstate.KindTranscript }

// agentData is the adapter-owned manifest extension. Pi does not persist the
// CLI version, so the manifest writer version is the supported floor and this
// field records the native session format version that was actually read.
type agentData struct {
	SessionFormatVersion int `json:"sessionFormatVersion"`
}

func (State) RecordInfo(payload []byte) (agentstate.RecordInfo, error) {
	var entry struct {
		Type string `json:"type"`
		ID   string `json:"id,omitempty"`
		CWD  string `json:"cwd,omitempty"`
	}
	if err := json.Unmarshal(payload, &entry); err != nil {
		return agentstate.RecordInfo{}, err
	}
	if entry.Type != "session" {
		return agentstate.RecordInfo{}, nil
	}
	// The header "version" is Pi's session format (1–3), not a CLI version. The
	// engine needs a CLI version for its compatibility gate; the supported
	// floor is used and the real format version travels in agentData.
	return agentstate.RecordInfo{SessionID: entry.ID, CWD: entry.CWD, Version: MinCLIVersion}, nil
}

func (State) SourceCWD(scans map[string]agentstate.Scan, layout agentstate.Layout, sourceOS string) (string, error) {
	counts := map[string]int{}
	for _, scan := range scans {
		for cwd, n := range scan.CWDs {
			if strings.TrimSpace(cwd) != "" {
				counts[cwd] += n
			}
		}
	}
	if len(counts) == 0 {
		return "", fmt.Errorf("%w：Pi 会话没有记录的 cwd", agentstate.ErrSessionMismatch)
	}
	best := ""
	bestCount := -1
	for cwd, n := range counts {
		if n > bestCount || (n == bestCount && cwd < best) {
			best, bestCount = cwd, n
		}
	}
	for cwd := range counts {
		if !agentstate.CwdEquivalent(cwd, best, sourceOS) {
			return "", fmt.Errorf("%w：记录中的 cwd %q 与源工作目录 %q 不一致", agentstate.ErrSessionMismatch, cwd, best)
		}
	}
	encoded := EncodeSessionDir(best)
	if sourceOS == "windows" {
		if !strings.EqualFold(encoded, layout.ProjectDir) {
			return "", fmt.Errorf("%w：源项目目录 %q 与工作目录编码 %q 不一致", agentstate.ErrSessionMismatch, layout.ProjectDir, encoded)
		}
	} else if encoded != layout.ProjectDir {
		return "", fmt.Errorf("%w：源项目目录 %q 与工作目录编码 %q 不一致", agentstate.ErrSessionMismatch, layout.ProjectDir, encoded)
	}
	return best, nil
}

func (State) EncodeData(_ context.Context, _ sessions.Session, layout agentstate.Layout, _ []agentstate.SourceFile) (json.RawMessage, error) {
	header, err := ReadHeader(layout.MainFile)
	if err != nil {
		return nil, err
	}
	version := header.Version
	if version <= 0 {
		version = 1
	}
	raw, err := json.Marshal(agentData{SessionFormatVersion: version})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (State) ValidateManifest(m agentstate.Manifest) error {
	if m.Agent != Agent {
		return fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, m.Agent)
	}
	if !ValidSessionID(m.NativeSessionID) {
		return agentstate.ManifestError("Pi 原生会话 ID 格式无效：%s", m.NativeSessionID)
	}
	if m.SourceCWD == "" {
		return agentstate.ManifestError("缺少源工作目录")
	}
	encoded := EncodeSessionDir(m.SourceCWD)
	if m.SourceOS == "windows" {
		if !strings.EqualFold(m.SourceProjectDir, encoded) {
			return agentstate.ManifestError("源项目目录 %q 与工作目录编码 %q 不一致", m.SourceProjectDir, encoded)
		}
	} else if m.SourceProjectDir != encoded {
		return agentstate.ManifestError("源项目目录 %q 与工作目录编码 %q 不一致", m.SourceProjectDir, encoded)
	}
	if len(m.Files) != 1 {
		return agentstate.ManifestError("Pi 状态包必须恰好包含 1 个会话文件，实际为 %d", len(m.Files))
	}
	return (State{}).ValidateFile(m, m.Files[0])
}

func (State) ValidateFile(m agentstate.Manifest, f agentstate.File) error {
	if f.Kind != agentstate.KindTranscript {
		return agentstate.ManifestError("Pi 文件类型必须为 %q，实际为 %q", agentstate.KindTranscript, f.Kind)
	}
	rest, ok := cutEncodedPrefix(m, f.Path)
	if !ok {
		return agentstate.ManifestError("Pi 会话文件 %s 不在源编码目录 %s 下", f.Path, "sessions/"+m.SourceProjectDir+"/")
	}
	if rest == "" || strings.Contains(rest, "/") || !strings.EqualFold(filepath.Ext(rest), ".jsonl") {
		return agentstate.ManifestError("Pi 会话文件名无效：%s", f.Path)
	}
	return nil
}

// cutEncodedPrefix removes the source encoded-cwd directory from a logical Pi
// path. Windows manifests compare that directory case-insensitively because
// the native store may have been created with a different path casing.
func cutEncodedPrefix(m agentstate.Manifest, logical string) (string, bool) {
	prefix := "sessions/" + m.SourceProjectDir + "/"
	if len(logical) < len(prefix) {
		return "", false
	}
	if strings.HasPrefix(logical, prefix) {
		return logical[len(prefix):], true
	}
	if m.SourceOS == "windows" && strings.EqualFold(logical[:len(prefix)], prefix) {
		return logical[len(prefix):], true
	}
	return "", false
}

func (State) FileKinds() map[string]bool {
	return map[string]bool{agentstate.KindTranscript: true}
}

func (State) ValidateData(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var data agentData
	if err := json.Unmarshal(raw, &data); err != nil {
		return agentstate.ManifestError("Pi agentData 不是合法 JSON：%v", err)
	}
	if data.SessionFormatVersion < 1 || data.SessionFormatVersion > 3 {
		return agentstate.ManifestError("Pi agentData 的会话格式版本 %d 不受支持", data.SessionFormatVersion)
	}
	return nil
}

func (State) ValidateTarget(agentstate.Manifest, agentstate.Target) error { return nil }

func (State) TargetRoot(home, targetCWD string) (string, error) {
	if strings.TrimSpace(targetCWD) == "" {
		return "", fmt.Errorf("%w：目标工作目录为空", agentstate.ErrTargetCWDMissing)
	}
	return SessionDir(home, targetCWD), nil
}

func (State) TargetRel(m agentstate.Manifest, logical, targetCWD string) (string, error) {
	rest, ok := cutEncodedPrefix(m, logical)
	if !ok {
		return "", agentstate.ManifestError("Pi 文件 %s 不在源编码目录下", logical)
	}
	if rest == "" || strings.Contains(rest, "/") {
		return "", agentstate.ManifestError("Pi 文件 %s 不是单层会话文件", logical)
	}
	return "sessions/" + EncodeSessionDir(targetCWD) + "/" + rest, nil
}

func (State) Transforms(kind string) bool { return kind == agentstate.KindTranscript }

func (State) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	return RewriteTranscript(ctx, dst, src, opts)
}

// Dependencies declares the Pi package closure. The session file is the whole
// native conversation; login and model configuration stay device-local.
func (State) Dependencies(_ agentstate.Layout, _ []agentstate.SourceFile) []agentstate.Dependency {
	return []agentstate.Dependency{
		{
			Name:   "session-file",
			Status: agentstate.DependencyVerified,
			Reason: "Pi 会话 JSONL 已采集并通过头部 ID 与 cwd 校验",
		},
		{
			Name:   "pi-config",
			Status: agentstate.DependencyPartial,
			Reason: "auth.json / settings.json / models-store.json 未打包，恢复后是否沿用目标设备登录态未证明",
		},
	}
}
