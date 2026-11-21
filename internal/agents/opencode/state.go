package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	command "agentrepo/internal/agents/command"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/platform/safefs"
	sessions "agentrepo/internal/sessions"
)

const (
	// MinCLIVersion and MaxCLIVersion define the supported OpenCode CLI window
	// for native state export/import (see ADR-0007 §8).
	MinCLIVersion = "2.3.0"
	MaxCLIVersion = "2.4.0"

	packageLogicalPath = "package.json"
)

// State implements agentstate.Adapter and agentstate.OpaquePackageAdapter for
// OpenCode by exporting and importing the session's inner JSON payload via CLI.
type State struct {
	Runner Runner
	Now    func() time.Time
}

var (
	_ agentstate.Adapter              = State{}
	_ agentstate.OpaquePackageAdapter = State{}
	_ agentstate.AttachmentDiscoverer = State{}
	_ agentstate.AttachmentSourceCWD  = State{}
	_ sessions.SessionIDValidator     = State{}
)

type versionRunner interface {
	Version(ctx context.Context, home string) (string, error)
}

type importRunner interface {
	ImportSession(ctx context.Context, home, filePath, directory string) ([]byte, error)
}

func unsupportedStateError() error {
	return fmt.Errorf("%w：OpenCode 仅支持不透明状态包，不支持文件级布局/重写（见 ADR-0007）", agentstate.ErrUnsupported)
}

func (s State) runner() Runner {
	if s.Runner != nil {
		return s.Runner
	}
	return ExecRunner{}
}

func (State) Name() string { return Agent }

func (State) ValidSessionID(id string) bool { return ValidSessionID(id) }

func (State) VersionRange() (agentstate.Version, agentstate.Version) {
	return agentstate.MustParseVersion(MinCLIVersion), agentstate.MustParseVersion(MaxCLIVersion)
}

func (s State) ExportPackage(ctx context.Context, session sessions.Session, upload agentstate.UploadFunc) (agentstate.ExportResult, error) {
	if session.Agent != Agent {
		return agentstate.ExportResult{}, fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, session.Agent)
	}
	if !ValidSessionID(session.ID) {
		return agentstate.ExportResult{}, agentstate.ManifestError("原生会话 ID 格式无效：%s", session.ID)
	}
	if upload == nil {
		return agentstate.ExportResult{}, fmt.Errorf("缺少状态包对象上传器")
	}

	home, err := s.ResolveHome(session.Home)
	if err != nil {
		return agentstate.ExportResult{}, err
	}

	runner := s.runner()
	vr, ok := runner.(versionRunner)
	if !ok {
		return agentstate.ExportResult{}, fmt.Errorf("OpenCode runner 不支持 CLI 版本探测")
	}
	verOut, err := vr.Version(ctx, home)
	if err != nil {
		return agentstate.ExportResult{}, fmt.Errorf("%w：%v", agentstate.ErrProbeFailed, err)
	}
	ver, ok := s.ParseVersion(verOut)
	if !ok {
		return agentstate.ExportResult{}, fmt.Errorf("%w：无法解析 OpenCode CLI 版本 %q", agentstate.ErrProbeFailed, sanitizeLine(verOut))
	}
	if !agentstate.VersionInRange(s, ver) {
		return agentstate.ExportResult{}, fmt.Errorf("%w：%s", agentstate.ErrCLIVersionUnsupported, ver.String())
	}

	data, payload, err := exportSessionRaw(ctx, runner, home, session.ID)
	if err != nil {
		return agentstate.ExportResult{}, err
	}
	if data.Info.ID != session.ID {
		return agentstate.ExportResult{}, fmt.Errorf("%w：导出会话 ID %s 与请求 %s 不一致", agentstate.ErrSessionMismatch, data.Info.ID, session.ID)
	}
	if data.Info.Location.Directory == "" {
		return agentstate.ExportResult{}, agentstate.ManifestError("OpenCode 会话 %s 缺少 info.location.directory", session.ID)
	}

	payloadSHA := sha256Hex(payload)
	if err := uploadBytes(ctx, upload, "agentstate-opencode-pkg-*", agentstate.KindOpaque, payload, payloadSHA); err != nil {
		return agentstate.ExportResult{}, err
	}

	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	manifest := agentstate.Manifest{
		Format:          agentstate.ManifestFormat,
		Agent:           Agent,
		CLIVersion:      ver.String(),
		NativeSessionID: session.ID,
		SessionKey:      sessions.Key(Agent, session.ID),
		SourceOS:        runtime.GOOS,
		SourceCWD:       data.Info.Location.Directory,
		Files: []agentstate.File{{
			Path:   packageLogicalPath,
			Kind:   agentstate.KindOpaque,
			SHA256: payloadSHA,
		}},
		CreatedAt: now,
	}
	if err := s.ValidateManifest(manifest); err != nil {
		return agentstate.ExportResult{}, err
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return agentstate.ExportResult{}, fmt.Errorf("无法序列化原生状态包清单：%w", err)
	}
	manifestJSON = append(manifestJSON, '\n')
	manifestSHA := sha256Hex(manifestJSON)
	if err := uploadBytes(ctx, upload, "agentstate-manifest-*", agentstate.KindManifest, manifestJSON, manifestSHA); err != nil {
		return agentstate.ExportResult{}, err
	}

	return agentstate.ExportResult{
		Manifest:       manifest,
		ManifestJSON:   manifestJSON,
		ManifestSHA256: manifestSHA,
	}, nil
}

func (s State) RestorePackage(ctx context.Context, staged agentstate.Staged, target agentstate.Target) error {
	if len(staged.Files) != 1 {
		return agentstate.ManifestError("OpenCode 暂存包必须恰好包含 1 个文件，实际为 %d", len(staged.Files))
	}
	srcPath, ok := staged.Files[packageLogicalPath]
	if !ok {
		return agentstate.ManifestError("清单文件未暂存：%s", packageLogicalPath)
	}
	if staged.Root != "" && !safefs.WithinOrEqual(staged.Root, srcPath) {
		return fmt.Errorf("%w：暂存文件越界：%s", agentstate.ErrUnsafePath, srcPath)
	}
	info, err := os.Lstat(srcPath)
	if err != nil {
		return fmt.Errorf("无法读取暂存文件 %s：%w", packageLogicalPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w：暂存文件不是普通文件：%s", agentstate.ErrUnsafePath, packageLogicalPath)
	}
	payload, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("无法读取暂存状态包 %s：%w", packageLogicalPath, err)
	}

	var stagedData ExportData
	if err := json.Unmarshal(payload, &stagedData); err != nil {
		return agentstate.ManifestError("解析 OpenCode 状态包失败：%v", err)
	}
	sessionID := stagedData.Info.ID
	if !ValidSessionID(sessionID) {
		return agentstate.ManifestError("OpenCode 状态包会话 ID 无效：%q", sessionID)
	}

	home, err := s.ResolveHome(target.Home)
	if err != nil {
		return err
	}
	targetCWD := target.CWD
	if targetCWD == "" {
		targetCWD = stagedData.Info.Location.Directory
	}
	if targetCWD == "" {
		return agentstate.ManifestError("缺少目标工作目录")
	}

	runner := s.runner()
	existing, _, err := exportSessionRaw(ctx, runner, home, sessionID)
	if err == nil {
		same, cmpErr := equalSessionContent(stagedData, existing)
		if cmpErr != nil {
			return fmt.Errorf("对比目标 OpenCode 会话 %s 失败：%w", sessionID, cmpErr)
		}
		if same {
			return nil
		}
		return agentstate.ManifestError("目标设备已存在同名会话且内容不同")
	}
	if !isNotFoundError(err) {
		return fmt.Errorf("检查目标 OpenCode 会话 %s 是否存在失败：%w", sessionID, err)
	}

	ir, ok := runner.(importRunner)
	if !ok {
		return fmt.Errorf("OpenCode runner 不支持会话导入")
	}

	// OpenCode CLI session import reads a JSON file path rather than stdin, so we
	// write a private unique temp file inside target.Home and clean it up in all
	// normal/error return paths; a residual file can remain only on hard crash.
	tmpPath, err := writeImportTempFile(home, payload)
	if err != nil {
		return err
	}
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	out, err := ir.ImportSession(ctx, home, tmpPath, targetCWD)
	if removeErr := os.Remove(tmpPath); removeErr != nil && !os.IsNotExist(removeErr) && err == nil {
		return fmt.Errorf("清理 OpenCode 导入临时文件失败：%w", removeErr)
	}
	if err != nil {
		return fmt.Errorf("OpenCode CLI 导入会话失败：%w", err)
	}
	wantConfirm := "Imported session: " + sessionID
	if !strings.Contains(string(out), wantConfirm) {
		return fmt.Errorf("OpenCode CLI 导入输出缺少确认 %q：%s", wantConfirm, sanitizeLine(string(out)))
	}
	return nil
}

func (State) Layout(sessions.Session) (agentstate.Layout, error) {
	return agentstate.Layout{}, unsupportedStateError()
}

func (State) Collect(agentstate.Layout) ([]agentstate.SourceFile, []string, error) {
	return nil, nil, unsupportedStateError()
}

func (State) MainKind() string { return agentstate.KindOpaque }

func (State) RecordInfo([]byte) (agentstate.RecordInfo, error) {
	return agentstate.RecordInfo{}, unsupportedStateError()
}

func (State) SourceCWD(map[string]agentstate.Scan, agentstate.Layout, string) (string, error) {
	return "", unsupportedStateError()
}

func (State) EncodeData(context.Context, sessions.Session, agentstate.Layout, []agentstate.SourceFile) (json.RawMessage, error) {
	return nil, unsupportedStateError()
}

func (s State) ValidateManifest(m agentstate.Manifest) error {
	if m.Format != agentstate.ManifestFormat {
		return agentstate.ManifestError("OpenCode 仅支持清单格式 %q，实际为 %q", agentstate.ManifestFormat, m.Format)
	}
	if m.Agent != Agent {
		return fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, m.Agent)
	}
	if !ValidSessionID(m.NativeSessionID) {
		return agentstate.ManifestError("原生会话 ID 格式无效：%s", m.NativeSessionID)
	}
	if len(m.Files) != 1 {
		return agentstate.ManifestError("OpenCode 状态包必须恰好包含 1 个文件，实际为 %d", len(m.Files))
	}
	return s.ValidateFile(m, m.Files[0])
}

func (State) ValidateFile(_ agentstate.Manifest, f agentstate.File) error {
	if f.Kind != agentstate.KindOpaque {
		return agentstate.ManifestError("OpenCode 文件类型必须为 %q，实际为 %q", agentstate.KindOpaque, f.Kind)
	}
	if f.Path != packageLogicalPath {
		return agentstate.ManifestError("OpenCode 状态包文件路径必须为 %q，实际为 %q", packageLogicalPath, f.Path)
	}
	return nil
}

func (State) FileKinds() map[string]bool {
	return map[string]bool{agentstate.KindOpaque: true}
}

func (State) ValidateData(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	return agentstate.ManifestError("OpenCode 清单不应包含 agentData")
}

func (State) ValidateTarget(agentstate.Manifest, agentstate.Target) error {
	return nil
}

func (State) TargetRoot(home, _ string) (string, error) {
	if home == "" {
		return "", agentstate.ManifestError("缺少目标 OpenCode home")
	}
	return home, nil
}

func (State) TargetRel(agentstate.Manifest, string, string) (string, error) {
	return "", unsupportedStateError()
}

func (State) Transforms(string) bool { return false }

func (State) Rewrite(context.Context, io.Writer, io.Reader, agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	return agentstate.RewriteStats{}, unsupportedStateError()
}

func (State) DiscoverAttachments(context.Context, agentstate.Layout, []agentstate.SourceFile) ([]agentstate.AttachmentRefSource, error) {
	return nil, unsupportedStateError()
}

func (State) SourceCWDWithAttachments(map[string]agentstate.Scan, agentstate.Layout, string, []agentstate.AttachmentRefSource) (string, error) {
	return "", unsupportedStateError()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func uploadBytes(ctx context.Context, upload agentstate.UploadFunc, pattern, kind string, data []byte, wantSHA string) error {
	temp, err := os.CreateTemp("", pattern)
	if err != nil {
		return fmt.Errorf("无法创建状态包临时文件：%w", err)
	}
	name := temp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return fmt.Errorf("无法写入状态包临时文件：%w", err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("无法关闭状态包临时文件：%w", err)
	}
	digest, err := upload(ctx, name, kind)
	if err != nil {
		return fmt.Errorf("无法上传 %s 对象：%w", kind, err)
	}
	if digest != wantSHA {
		return fmt.Errorf("%s 对象上传返回的哈希 %q 与本地 %q 不一致", kind, digest, wantSHA)
	}
	return nil
}

func writeImportTempFile(home string, payload []byte) (string, error) {
	if err := os.MkdirAll(home, 0700); err != nil {
		return "", fmt.Errorf("无法准备 OpenCode 目标目录：%w", err)
	}
	temp, err := os.CreateTemp(home, "agentrepo-opencode-import-*.json")
	if err != nil {
		return "", fmt.Errorf("无法创建 OpenCode 导入临时文件：%w", err)
	}
	name := temp.Name()
	if !safefs.WithinOrEqual(home, name) {
		_ = temp.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("%w：导入临时文件越界：%s", agentstate.ErrUnsafePath, name)
	}
	if err := os.Chmod(name, 0600); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("无法设置 OpenCode 导入临时文件权限：%w", err)
	}
	if _, err := temp.Write(payload); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("无法写入 OpenCode 导入临时文件：%w", err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("无法关闭 OpenCode 导入临时文件：%w", err)
	}
	return name, nil
}

func equalSessionContent(a, b ExportData) (bool, error) {
	if a.Info.ID != b.Info.ID {
		return false, nil
	}
	ca, err := canonicalMessagesJSON(a.Messages)
	if err != nil {
		return false, err
	}
	cb, err := canonicalMessagesJSON(b.Messages)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ca, cb), nil
}

func canonicalMessagesJSON(msgs []json.RawMessage) ([]byte, error) {
	if msgs == nil {
		msgs = []json.RawMessage{}
	}
	raw, err := json.Marshal(msgs)
	if err != nil {
		return nil, err
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}

func (State) CLI() command.CLI { return CLI }

func (State) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode"), nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", agentstate.ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".local", "share", "opencode"), nil
}

func (State) ProbeEnv(base []string, home string) []string {
	return command.Environment(CLI, home, base)
}

func (State) VersionArgs() []string { return []string{"--version"} }

// VersionProbeTimeout and AuthProbeTimeout keep the probes bounded but large
// enough for OpenCode's bundled runtime cold start (measured 6.5s once, then
// under a second). They remain read-only commands.
func (State) VersionProbeTimeout() time.Duration { return 10 * time.Second }
func (State) AuthProbeTimeout() time.Duration    { return 15 * time.Second }

func (State) AuthArgs() []string { return []string{"auth", "list", "--format", "json"} }

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	return agentstate.ParseVersion(text)
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	var entries []struct {
		ID          string            `json:"id"`
		Connections []json.RawMessage `json:"connections"`
	}
	if err := json.Unmarshal([]byte(text), &entries); err != nil {
		return agentstate.AuthStatus{Detail: "认证状态输出不是合法 JSON"}, nil
	}
	methods := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	ready := false
	for _, entry := range entries {
		if len(entry.Connections) == 0 {
			continue
		}
		ready = true
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		methods = append(methods, id)
	}
	if !ready {
		return agentstate.AuthStatus{Detail: "OpenCode 未配置可用认证，请先运行 opencode auth login"}, nil
	}
	return agentstate.AuthStatus{
		Ready:  true,
		Method: strings.Join(methods, ","),
	}, nil
}
