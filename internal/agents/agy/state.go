package agy

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	command "agentrepo/internal/agents/command"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/safefs"
	sessions "agentrepo/internal/sessions"
)

const (
	// MinCLIVersion and MaxCLIVersion define the supported Antigravity CLI
	// window for native state export/restore (see ADR-0008 §1).
	MinCLIVersion = "1.5.0"
	MaxCLIVersion = "1.6.0"

	packageLogicalPath = "package.tar"
	packageMetaPath    = "meta.json"
	packageDBPath      = "conversation.db"
	packageBrainPrefix = "brain/"

	maxPackageBytes = 128 << 20
	maxPackageFiles = 4096
)

// PackageMeta is stored as meta.json inside package.tar.
type PackageMeta struct {
	ID           string `json:"id"`
	SourceCWD    string `json:"sourceCwd"`
	WorkspaceURI string `json:"workspaceUri,omitempty"`
	Title        string `json:"title,omitempty"`
	CLIVersion   string `json:"cliVersion,omitempty"`
}

// State implements agentstate.Adapter and agentstate.OpaquePackageAdapter for
// Antigravity CLI.
type State struct {
	Runner Runner
	Now    func() time.Time
}

var (
	_ agentstate.Adapter              = State{}
	_ agentstate.OpaquePackageAdapter = State{}
	_ agentstate.VersionProbeTimer    = State{}
	_ agentstate.AuthProbeTimer       = State{}
	_ agentstate.AttachmentDiscoverer = State{}
	_ agentstate.AttachmentSourceCWD  = State{}
)

func unsupportedStateError() error {
	return fmt.Errorf("%w：Antigravity CLI 使用不透明状态包，不支持文件级路径映射（见 ADR-0008）", agentstate.ErrUnsupported)
}

func (s State) runner() Runner {
	if s.Runner != nil {
		return s.Runner
	}
	return ExecRunner{}
}

func (State) Name() string { return Agent }

func (State) VersionRange() (agentstate.Version, agentstate.Version) {
	return agentstate.MustParseVersion(MinCLIVersion), agentstate.MustParseVersion(MaxCLIVersion)
}

func (State) CLI() command.CLI { return CLI }

func (State) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", agentstate.ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".gemini", appDataDirCLI), nil
}

func (State) ProbeEnv(base []string, home string) []string {
	return ProbeEnvForHome(base, home)
}

func (State) VersionArgs() []string { return []string{"--version"} }
func (State) AuthArgs() []string    { return []string{"models"} }

func (State) VersionProbeTimeout() time.Duration { return 10 * time.Second }
func (State) AuthProbeTimeout() time.Duration    { return 15 * time.Second }

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	return agentstate.ParseVersion(text)
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Fetching ") {
			continue
		}
		if strings.Contains(trimmed, "\t") {
			return agentstate.AuthStatus{
				Ready:  true,
				Method: Agent,
			}, nil
		}
	}
	return agentstate.AuthStatus{Detail: "Antigravity CLI 未就绪，请先运行 agy 完成登录"}, nil
}

func (s State) ExportPackage(ctx context.Context, session sessions.Session, upload agentstate.UploadFunc) (agentstate.ExportResult, error) {
	if session.Agent != Agent {
		return agentstate.ExportResult{}, fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, session.Agent)
	}
	if !sessions.ValidSessionID(session.ID) {
		return agentstate.ExportResult{}, agentstate.ManifestError("原生会话 ID 格式无效：%s", session.ID)
	}
	if upload == nil {
		return agentstate.ExportResult{}, fmt.Errorf("缺少状态包对象上传器")
	}

	home, err := s.ResolveHome(session.Home)
	if err != nil {
		return agentstate.ExportResult{}, err
	}

	verOut, err := s.runner().Version(ctx, home)
	if err != nil {
		return agentstate.ExportResult{}, fmt.Errorf("%w：%v", agentstate.ErrProbeFailed, err)
	}
	ver, ok := s.ParseVersion(verOut)
	if !ok {
		return agentstate.ExportResult{}, fmt.Errorf("%w：无法解析 Antigravity CLI 版本 %q", agentstate.ErrProbeFailed, sanitizeDiag(verOut))
	}
	if !agentstate.VersionInRange(s, ver) {
		return agentstate.ExportResult{}, fmt.Errorf("%w：%s", agentstate.ErrCLIVersionUnsupported, ver.String())
	}

	dbPath := nativeConversationDBPath(home, session.ID)
	if !fileExistsRegular(dbPath) {
		return agentstate.ExportResult{}, fmt.Errorf("找不到 agy 会话数据库：%s", dbPath)
	}

	tmpSnap, err := os.CreateTemp("", "agy-export-db-*")
	if err != nil {
		return agentstate.ExportResult{}, fmt.Errorf("无法创建临时快照文件：%w", err)
	}
	snapPath := tmpSnap.Name()
	_ = tmpSnap.Close()
	defer func() { _ = os.Remove(snapPath) }()

	if err := snapshotConversationDB(dbPath, snapPath); err != nil {
		return agentstate.ExportResult{}, err
	}
	dbBytes, err := safefs.ReadBounded(ctx, snapPath, maxPackageBytes)
	if err != nil {
		return agentstate.ExportResult{}, fmt.Errorf("读取 agy 会话数据库快照失败：%w", err)
	}

	wsURI, cascadeID, err := readConversationMetadata(snapPath)
	if err != nil {
		return agentstate.ExportResult{}, fmt.Errorf("读取 agy 会话元数据失败：%w", err)
	}
	if cascadeID != "" && cascadeID != session.ID {
		return agentstate.ExportResult{}, fmt.Errorf("%w：数据库会话 ID %s 与请求 %s 不一致", agentstate.ErrSessionMismatch, cascadeID, session.ID)
	}

	sourceCWD := fileURIToPath(wsURI)
	if sourceCWD == "" {
		sourceCWD = session.CWD
	}
	if sourceCWD == "" {
		return agentstate.ExportResult{}, agentstate.ManifestError("agy 会话 %s 缺少工作目录", session.ID)
	}

	brainFiles, err := collectBrainFiles(ctx, filepath.Join(home, brainDir, session.ID), maxPackageBytes-int64(len(dbBytes)))
	if err != nil {
		return agentstate.ExportResult{}, err
	}

	meta := PackageMeta{
		ID:           session.ID,
		SourceCWD:    sourceCWD,
		WorkspaceURI: wsURI,
		Title:        session.Title,
		CLIVersion:   ver.String(),
	}
	pkgBytes, err := buildPackageTar(meta, dbBytes, brainFiles)
	if err != nil {
		return agentstate.ExportResult{}, err
	}

	pkgSHA := sha256Hex(pkgBytes)
	if err := uploadBytes(ctx, upload, "agentstate-agy-pkg-*", agentstate.KindOpaque, pkgBytes, pkgSHA); err != nil {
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
		SourceCWD:       sourceCWD,
		Files: []agentstate.File{{
			Path:   packageLogicalPath,
			Kind:   agentstate.KindOpaque,
			SHA256: pkgSHA,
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
		return agentstate.ManifestError("Antigravity 状态包必须恰好包含 1 个文件，实际为 %d", len(staged.Files))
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
	pkgBytes, err := safefs.ReadBounded(ctx, srcPath, maxPackageBytes)
	if err != nil {
		return fmt.Errorf("无法读取暂存状态包 %s：%w", packageLogicalPath, err)
	}

	meta, dbBytes, brainFiles, err := unpackPackageTar(pkgBytes)
	if err != nil {
		return err
	}
	if !sessions.ValidSessionID(meta.ID) {
		return agentstate.ManifestError("Antigravity 状态包会话 ID 无效：%q", meta.ID)
	}

	home, err := s.ResolveHome(target.Home)
	if err != nil {
		return err
	}
	targetCWD := target.CWD
	if targetCWD == "" {
		targetCWD = meta.SourceCWD
	}
	if targetCWD == "" {
		return agentstate.ManifestError("缺少目标工作目录")
	}

	// Stage the DB to a private temp file inside target home, rewrite its
	// trajectory_metadata_blob workspace URI, and verify integrity before
	// checking collisions or committing.
	convsDir := filepath.Join(home, conversationsDir)
	if err := os.MkdirAll(convsDir, 0o700); err != nil {
		return fmt.Errorf("无法准备 agy 会话目录：%w", err)
	}
	tempDB, err := os.CreateTemp(convsDir, ".agentrepo-restore-*.db")
	if err != nil {
		return fmt.Errorf("无法创建 agy 临时数据库：%w", err)
	}
	tempDBPath := tempDB.Name()
	if _, err := tempDB.Write(dbBytes); err != nil {
		_ = tempDB.Close()
		_ = os.Remove(tempDBPath)
		return err
	}
	if err := tempDB.Close(); err != nil {
		_ = os.Remove(tempDBPath)
		return err
	}
	defer func() { _ = os.Remove(tempDBPath) }()

	if err := rewriteConversationWorkspaceURI(tempDBPath, meta, targetCWD); err != nil {
		return err
	}
	if err := verifyConversationIntegrity(tempDBPath, meta.ID); err != nil {
		return err
	}

	dstDBPath := nativeConversationDBPath(home, meta.ID)
	if _, statErr := os.Lstat(dstDBPath); statErr == nil {
		same, cmpErr := equalConversationState(dstDBPath, tempDBPath)
		if cmpErr != nil {
			return fmt.Errorf("对比目标 agy 会话 %s 失败：%w", meta.ID, cmpErr)
		}
		if same {
			return nil
		}
		if !target.ReplaceExisting {
			return agentstate.ManifestError("目标设备已存在同名会话且内容不同")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}

	// Write brain/<id>/ files first, then atomically commit conversations/<id>.db last.
	targetBrainRoot := filepath.Join(home, brainDir, meta.ID)
	if err := writeBrainFiles(home, targetBrainRoot, brainFiles); err != nil {
		return err
	}
	finalDBBytes, err := os.ReadFile(tempDBPath)
	if err != nil {
		return fmt.Errorf("读取已改写 agy 会话数据库失败：%w", err)
	}
	if err := atomicfile.Write(dstDBPath, finalDBBytes); err != nil {
		return fmt.Errorf("写入 agy 会话数据库失败：%w", err)
	}
	// Drop any stale WAL/SHM sidecars left by a replaced conversation DB so
	// SQLite does not replay old frames over the newly restored database.
	_ = os.Remove(dstDBPath + "-wal")
	_ = os.Remove(dstDBPath + "-shm")
	return nil
}

func rewriteConversationWorkspaceURI(dbPath string, meta PackageMeta, targetCWD string) error {
	newURI := pathToFileURI(targetCWD)
	var oldURIs []string
	for _, candidate := range []string{meta.WorkspaceURI, pathToFileURI(meta.SourceCWD)} {
		if candidate != "" && candidate != newURI {
			oldURIs = append(oldURIs, candidate)
		}
	}
	if len(oldURIs) == 0 {
		return nil
	}

	clean, err := safefs.PlainAbsolutePath(dbPath, true)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(clean))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var blob []byte
	err = db.QueryRow(`SELECT data FROM trajectory_metadata_blob WHERE id = 'main'`).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) || len(blob) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取 agy trajectory_metadata_blob 失败：%w", err)
	}
	patched, changed, err := rewriteTrajectoryMetadataWorkspaceURI(blob, oldURIs, newURI)
	if err != nil {
		return fmt.Errorf("改写 agy 工作区 URI 失败：%w", err)
	}
	if !changed {
		return nil
	}
	if _, err := db.Exec(`UPDATE trajectory_metadata_blob SET data = ? WHERE id = 'main'`, patched); err != nil {
		return fmt.Errorf("更新 agy trajectory_metadata_blob 失败：%w", err)
	}
	return nil
}

func equalConversationState(existingPath, stagedPath string) (bool, error) {
	sigA, err := conversationContentSignature(existingPath)
	if err != nil {
		return false, err
	}
	sigB, err := conversationContentSignature(stagedPath)
	if err != nil {
		return false, err
	}
	return sigA == sigB, nil
}

func conversationContentSignature(dbPath string) (string, error) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return "", err
	}
	defer db.Close()

	h := sha256.New()
	var tid, cid string
	if err := db.QueryRow(`SELECT trajectory_id, cascade_id FROM trajectory_meta LIMIT 1`).Scan(&tid, &cid); err != nil {
		return "", err
	}
	fmt.Fprintf(h, "%s|%s\n", tid, cid)

	var metaBlob []byte
	if err := db.QueryRow(`SELECT data FROM trajectory_metadata_blob WHERE id = 'main'`).Scan(&metaBlob); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	fmt.Fprintf(h, "meta:%d:", len(metaBlob))
	h.Write(metaBlob)
	h.Write([]byte{'\n'})

	rows, err := db.Query(`SELECT idx, step_type, status, step_payload FROM steps ORDER BY idx`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var idx, stepType, status int
		var payload []byte
		if err := rows.Scan(&idx, &stepType, &status, &payload); err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%d:%d:%d:", idx, stepType, status)
		h.Write(payload)
		h.Write([]byte{'\n'})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type tarFileEntry struct {
	rel  string
	data []byte
}

func collectBrainFiles(ctx context.Context, brainRoot string, budget int64) ([]tarFileEntry, error) {
	st, err := os.Lstat(brainRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, fmt.Errorf("%w：agy brain 目录必须是普通目录：%s", agentstate.ErrUnsafePath, brainRoot)
	}

	var entries []tarFileEntry
	var total int64
	err = filepath.WalkDir(brainRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w：agy brain 包含符号链接：%s", agentstate.ErrUnsafePath, p)
		}
		if d.IsDir() {
			return nil
		}
		if len(entries) >= maxPackageFiles {
			return agentstate.ManifestError("agy brain 文件数量超过 %d 上限", maxPackageFiles)
		}
		rel, err := filepath.Rel(brainRoot, p)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if isCredentialLikeName(slash) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if total+info.Size() > budget {
			return agentstate.ManifestError("agy 状态包总大小超过 %d 字节上限", maxPackageBytes)
		}
		data, err := safefs.ReadBounded(ctx, p, info.Size()+1)
		if err != nil {
			return err
		}
		total += int64(len(data))
		entries = append(entries, tarFileEntry{rel: slash, data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	return entries, nil
}

func isCredentialLikeName(rel string) bool {
	lower := strings.ToLower(path.Base(rel))
	return strings.Contains(lower, "token") || strings.Contains(lower, "credential") || strings.Contains(lower, "secret")
}

func buildPackageTar(meta PackageMeta, dbBytes []byte, brainFiles []tarFileEntry) ([]byte, error) {
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	metaBytes = append(metaBytes, '\n')

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeEntry := func(name string, data []byte) error {
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o600,
			Size:    int64(len(data)),
			ModTime: time.Unix(0, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}

	if err := writeEntry(packageMetaPath, metaBytes); err != nil {
		return nil, err
	}
	if err := writeEntry(packageDBPath, dbBytes); err != nil {
		return nil, err
	}
	for _, f := range brainFiles {
		if err := writeEntry(packageBrainPrefix+f.rel, f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unpackPackageTar(pkgBytes []byte) (PackageMeta, []byte, []tarFileEntry, error) {
	tr := tar.NewReader(bytes.NewReader(pkgBytes))
	var meta PackageMeta
	var hasMeta, hasDB bool
	var dbBytes []byte
	var brainFiles []tarFileEntry
	var total int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return PackageMeta{}, nil, nil, agentstate.ManifestError("解析 agy 状态包 tar 失败：%v", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return PackageMeta{}, nil, nil, fmt.Errorf("%w：agy 状态包包含非普通文件 %q", agentstate.ErrUnsafePath, hdr.Name)
		}
		if hdr.Size < 0 || total+hdr.Size > maxPackageBytes {
			return PackageMeta{}, nil, nil, agentstate.ManifestError("agy 状态包解压大小超过上限")
		}
		if err := agentstate.ValidateLogicalPath(hdr.Name); err != nil {
			return PackageMeta{}, nil, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return PackageMeta{}, nil, nil, err
		}
		if int64(len(data)) != hdr.Size {
			return PackageMeta{}, nil, nil, agentstate.ManifestError("agy 状态包条目 %q 长度不匹配", hdr.Name)
		}
		total += int64(len(data))

		switch {
		case hdr.Name == packageMetaPath:
			if err := json.Unmarshal(data, &meta); err != nil {
				return PackageMeta{}, nil, nil, agentstate.ManifestError("解析 agy 状态包元数据失败：%v", err)
			}
			hasMeta = true
		case hdr.Name == packageDBPath:
			dbBytes = data
			hasDB = true
		case strings.HasPrefix(hdr.Name, packageBrainPrefix):
			rel := strings.TrimPrefix(hdr.Name, packageBrainPrefix)
			if rel == "" || len(brainFiles) >= maxPackageFiles {
				return PackageMeta{}, nil, nil, agentstate.ManifestError("agy brain 条目无效或超限")
			}
			brainFiles = append(brainFiles, tarFileEntry{rel: rel, data: data})
		default:
			return PackageMeta{}, nil, nil, agentstate.ManifestError("agy 状态包包含未知条目 %q", hdr.Name)
		}
	}
	if !hasMeta || !hasDB {
		return PackageMeta{}, nil, nil, agentstate.ManifestError("agy 状态包缺少元数据或数据库")
	}
	return meta, dbBytes, brainFiles, nil
}

func readPackageTranscript(pkgBytes []byte) (PackageMeta, [][]byte, error) {
	meta, _, brainFiles, err := unpackPackageTar(pkgBytes)
	if err != nil {
		return PackageMeta{}, nil, err
	}
	wantRel := path.Join(transcriptSubdir, transcriptFile)
	for _, f := range brainFiles {
		if f.rel != wantRel {
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(f.data))
		scanner.Buffer(make([]byte, 0, 64<<10), maxNativeLineSize)
		var records [][]byte
		for scanner.Scan() {
			trimmed := bytes.TrimSpace(scanner.Bytes())
			if len(trimmed) > 0 && json.Valid(trimmed) {
				cp := make([]byte, len(trimmed))
				copy(cp, trimmed)
				records = append(records, cp)
			}
		}
		if err := scanner.Err(); err != nil {
			return PackageMeta{}, nil, err
		}
		return meta, records, nil
	}
	return meta, nil, nil
}

func writeBrainFiles(home, targetBrainRoot string, entries []tarFileEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if !safefs.WithinOrEqual(home, targetBrainRoot) {
		return fmt.Errorf("%w：brain 目标路径越界：%s", agentstate.ErrUnsafePath, targetBrainRoot)
	}
	if err := os.MkdirAll(targetBrainRoot, 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		dst := filepath.Join(targetBrainRoot, filepath.FromSlash(entry.rel))
		if !safefs.WithinOrEqual(targetBrainRoot, dst) {
			return fmt.Errorf("%w：brain 文件越界：%s", agentstate.ErrUnsafePath, dst)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := atomicfile.Write(dst, entry.data); err != nil {
			return fmt.Errorf("写入 agy brain 文件 %s 失败：%w", entry.rel, err)
		}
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
		return agentstate.ManifestError("Antigravity 仅支持清单格式 %q，实际为 %q", agentstate.ManifestFormat, m.Format)
	}
	if m.Agent != Agent {
		return fmt.Errorf("%w：%s", agentstate.ErrUnsupportedAgent, m.Agent)
	}
	if !sessions.ValidSessionID(m.NativeSessionID) {
		return agentstate.ManifestError("原生会话 ID 格式无效：%s", m.NativeSessionID)
	}
	if len(m.Files) != 1 {
		return agentstate.ManifestError("Antigravity 状态包必须恰好包含 1 个文件，实际为 %d", len(m.Files))
	}
	return s.ValidateFile(m, m.Files[0])
}

func (State) ValidateFile(_ agentstate.Manifest, f agentstate.File) error {
	if f.Kind != agentstate.KindOpaque {
		return agentstate.ManifestError("Antigravity 文件类型必须为 %q，实际为 %q", agentstate.KindOpaque, f.Kind)
	}
	if f.Path != packageLogicalPath {
		return agentstate.ManifestError("Antigravity 状态包文件路径必须为 %q，实际为 %q", packageLogicalPath, f.Path)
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
	return agentstate.ManifestError("Antigravity 清单不应包含 agentData")
}

func (State) ValidateTarget(agentstate.Manifest, agentstate.Target) error {
	return nil
}

func (State) TargetRoot(home, _ string) (string, error) {
	if home == "" {
		return "", agentstate.ManifestError("缺少目标 Antigravity home")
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
