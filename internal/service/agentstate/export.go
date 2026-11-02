package agentstate

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
)

// UploadFunc stores one native file and returns its whole-file SHA-256. The
// caller closes over the transport (project, session key, part size), so this
// package stays independent of the hub and runner.
type UploadFunc func(ctx context.Context, path, kind string) (digest string, err error)

// ExportResult is one fully uploaded package. ManifestSHA256 addresses the
// canonical manifest bytes; the caller must bind it before publishing.
type ExportResult struct {
	Manifest       Manifest
	ManifestJSON   []byte
	ManifestSHA256 string
	Warnings       []string
}

// Export reads one Agent session without modifying it and uploads every native
// file plus the manifest. Only explicitly selected session files and native
// dependencies are packaged; credentials are never opened. Every native
// detail comes from the Agent's adapter.
func Export(ctx context.Context, session model.Session, upload UploadFunc) (ExportResult, error) {
	var result ExportResult
	if upload == nil {
		return result, errors.New("未提供上传函数")
	}
	adapter, ok := For(session.Agent)
	if !ok {
		return result, fmt.Errorf("%w：%s", ErrUnsupportedAgent, session.Agent)
	}
	layout, err := adapter.Layout(session)
	if err != nil {
		return result, err
	}
	files, skipped, err := adapter.Collect(layout)
	if err != nil {
		return result, err
	}

	var warnings []string
	for _, name := range skipped {
		warnings = append(warnings, fmt.Sprintf("已排除疑似凭据文件 %s", name))
	}
	scans := map[string]Scan{}
	var mainScan Scan
	haveMain := false
	for _, f := range files {
		if !adapter.Transforms(f.Kind) {
			continue
		}
		fileSessionID := f.SessionID
		if fileSessionID == "" {
			fileSessionID = layout.SessionID
		}
		scan, err := scanTranscript(f.NativePath, fileSessionID, adapter)
		if err != nil {
			return result, err
		}
		scans[f.Logical] = scan
		if f.Kind == adapter.MainKind() {
			mainScan = scan
			haveMain = true
		}
		if scan.Malformed > 0 {
			warnings = append(warnings, fmt.Sprintf("%s 有 %d 行无法解析，已跳过", filepath.Base(f.NativePath), scan.Malformed))
		}
		if scan.Unterminated {
			warnings = append(warnings, fmt.Sprintf("%s 的最后一条记录没有换行符，按已结束处理", filepath.Base(f.NativePath)))
		}
	}

	if !haveMain || mainScan.Records == 0 {
		return result, fmt.Errorf("%w：主记录没有可解析的记录", ErrIncompleteTranscript)
	}
	version, ok := highestVersion(scans)
	if !ok {
		return result, fmt.Errorf("%w：记录中没有版本信息", ErrCLIVersionUnsupported)
	}
	if !versionInRange(adapter, version) {
		return result, fmt.Errorf("%w：%s", ErrCLIVersionUnsupported, version)
	}
	sourceCWD, err := adapter.SourceCWD(scans, layout, runtime.GOOS)
	if err != nil {
		return result, err
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Logical < files[j].Logical })
	manifestFiles := make([]File, 0, len(files))
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		localDigest, err := hashFile(f.NativePath)
		if err != nil {
			return result, fmt.Errorf("无法计算 %s 的哈希：%w", filepath.Base(f.NativePath), err)
		}
		digest, err := upload(ctx, f.NativePath, f.Kind)
		if err != nil {
			return result, fmt.Errorf("无法上传 %s：%w", filepath.Base(f.NativePath), err)
		}
		if !validSHA256(digest) || digest != localDigest {
			return result, fmt.Errorf("上传 %s 返回的哈希 %q 与本地 %q 不一致",
				filepath.Base(f.NativePath), digest, localDigest)
		}
		after, err := os.Lstat(f.NativePath)
		if err != nil {
			return result, fmt.Errorf("无法复查 %s：%w", filepath.Base(f.NativePath), err)
		}
		if after.Size() != f.Size || !after.ModTime().Equal(f.ModTime) {
			return result, fmt.Errorf("%w：%s", ErrSourceChanged, f.NativePath)
		}
		manifestFiles = append(manifestFiles, File{Path: f.Logical, Kind: f.Kind, SHA256: digest})
	}

	agentData, err := adapter.EncodeData(ctx, session, layout, files)
	if err != nil {
		return result, err
	}
	// Recheck the entire closure after the final upload: an ancestor may have
	// changed while later files were being read. Never publish a mixed snapshot.
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		info, err := os.Lstat(f.NativePath)
		if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size || !info.ModTime().Equal(f.ModTime) {
			return result, fmt.Errorf("%w：%s", ErrSourceChanged, f.Logical)
		}
		digest, err := hashFile(f.NativePath)
		if err != nil || digest != manifestFiles[i].SHA256 {
			return result, fmt.Errorf("%w：%s", ErrSourceChanged, f.Logical)
		}
	}
	manifest := Manifest{
		Format:           ManifestFormat,
		Agent:            session.Agent,
		CLIVersion:       version.String(),
		NativeSessionID:  session.ID,
		SessionKey:       local.Key(session.Agent, session.ID),
		SourceOS:         runtime.GOOS,
		SourceCWD:        sourceCWD,
		SourceProjectDir: layout.ProjectDir,
		AgentData:        agentData,
		Files:            manifestFiles,
		CreatedAt:        time.Now().UTC(),
	}
	manifestJSON, err := MarshalManifest(manifest)
	if err != nil {
		return result, err
	}
	sum := sha256.Sum256(manifestJSON)
	manifestSHA := hex.EncodeToString(sum[:])

	if err := uploadManifest(ctx, upload, manifestJSON, manifestSHA); err != nil {
		return result, err
	}
	result.Manifest = manifest
	result.ManifestJSON = manifestJSON
	result.ManifestSHA256 = manifestSHA
	result.Warnings = warnings
	return result, nil
}

// collectCompanions returns the session's companion files and the names of
// credential-shaped files it left out. The documented layout never puts login
// material there, but a stray file must not reach the upload path.
func collectCompanions(sessionDir, projectDir, sessionID string) ([]SourceFile, []string, error) {
	info, err := os.Lstat(sessionDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取会话伴随目录：%w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, fmt.Errorf("%w：%s 不是普通目录", ErrUnsafePath, sessionDir)
	}
	var out []SourceFile
	var skipped []string
	err = filepath.WalkDir(sessionDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == sessionDir {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w：伴随路径是符号链接：%s", ErrUnsafePath, path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w：伴随路径不是普通文件：%s", ErrUnsafePath, path)
		}
		if isCredentialName(entry.Name()) {
			skipped = append(skipped, entry.Name())
			return nil
		}
		rel, err := filepath.Rel(sessionDir, path)
		if err != nil {
			return err
		}
		logicalRel := filepath.ToSlash(rel)
		out = append(out, SourceFile{
			NativePath: path,
			Logical:    "projects/" + projectDir + "/" + sessionID + "/" + logicalRel,
			Kind:       classifyCompanion(logicalRel),
			Size:       info.Size(),
			ModTime:    info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return out, skipped, nil
}

// credentialNames are file names that never belong in a state package, even if
// they appear under a session directory. Claude keeps them in the home root,
// outside the packaged subtree; this list is a second line of defence.
var credentialNames = map[string]bool{
	".credentials.json":   true,
	"credentials.json":    true,
	"auth.json":           true,
	"settings.json":       true,
	"settings.local.json": true,
	".env":                true,
}

func isCredentialName(name string) bool {
	return credentialNames[strings.ToLower(name)]
}

// classifyCompanion follows the documented Claude layout: only subagents/*.jsonl
// carries a rewritable transcript. Anything else, including a tool-results file
// with a .jsonl name, is copied verbatim.
func classifyCompanion(rel string) string {
	lower := strings.ToLower(rel)
	first, _, _ := strings.Cut(rel, "/")
	switch {
	case first == "tool-results":
		return KindToolResult
	case strings.HasSuffix(lower, ".meta.json"):
		return KindSubagentMeta
	case strings.HasPrefix(lower, "subagents/") && strings.HasSuffix(lower, ".jsonl"):
		return KindSubagentTranscript
	}
	return KindCompanion
}

func scanTranscript(path, sessionID string, adapter Adapter) (Scan, error) {
	scan := Scan{CWDs: map[string]int{}}
	file, err := os.Open(path)
	if err != nil {
		return scan, fmt.Errorf("无法读取原生记录：%w", err)
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	for {
		line, err := readLine(reader)
		if errors.Is(err, io.EOF) {
			return scan, nil
		}
		if err != nil {
			return scan, err
		}
		payload, _ := splitTerminator(line)
		payload = bytes.TrimPrefix(payload, []byte{0xEF, 0xBB, 0xBF})
		if len(bytes.TrimSpace(payload)) == 0 {
			continue
		}
		record, err := adapter.RecordInfo(payload)
		if err != nil {
			if len(line) == 0 || line[len(line)-1] != '\n' {
				return scan, fmt.Errorf("%w：%s 的最后一条记录无法解析", ErrIncompleteTranscript, filepath.Base(path))
			}
			scan.Malformed++
			continue
		}
		scan.Records++
		if !hasNewline(line) {
			scan.Unterminated = true
		}
		if record.SessionID != "" && record.SessionID != sessionID {
			return scan, fmt.Errorf("%w：%s 含有其他会话 %s", ErrSessionMismatch, filepath.Base(path), record.SessionID)
		}
		if record.CWD != "" {
			scan.CWDs[record.CWD]++
		}
		if v, ok := adapter.ParseVersion(record.Version); ok {
			if !scan.HaveVersion || v.Compare(scan.Version) > 0 {
				scan.Version = v
				scan.HaveVersion = true
			}
		}
	}
}

func hasNewline(line []byte) bool { return len(line) > 0 && line[len(line)-1] == '\n' }

func highestVersion(scans map[string]Scan) (Version, bool) {
	var best Version
	found := false
	for _, scan := range scans {
		if !scan.HaveVersion {
			continue
		}
		if !found || scan.Version.Compare(best) > 0 {
			best = scan.Version
			found = true
		}
	}
	return best, found
}

func chooseSourceCWD(scans map[string]Scan, projectDir, sourceOS string) (string, error) {
	counts := map[string]int{}
	for _, scan := range scans {
		for cwd, n := range scan.CWDs {
			counts[cwd] += n
		}
	}
	best := ""
	bestCount := -1
	for cwd, n := range counts {
		encoded := EncodeProjectDir(cwd)
		matches := encoded == projectDir
		if sourceOS == "windows" {
			matches = strings.EqualFold(encoded, projectDir)
		}
		if !matches {
			continue
		}
		if n > bestCount || (n == bestCount && cwd < best) {
			best = cwd
			bestCount = n
		}
	}
	if best == "" {
		return "", fmt.Errorf("%w：没有记录的 cwd 编码为项目目录 %s", ErrSessionMismatch, projectDir)
	}
	// Restore rewrites every top-level cwd, so any differing variant would make
	// the package unrestorable. Reject it here instead of after upload.
	for _, cwd := range slices.Sorted(maps.Keys(counts)) {
		if !cwdEquivalent(cwd, best, sourceOS) {
			return "", fmt.Errorf("%w：记录中的 cwd %q 与源工作目录 %q 不一致", ErrSessionMismatch, cwd, best)
		}
	}
	return best, nil
}

func uploadManifest(ctx context.Context, upload UploadFunc, data []byte, want string) error {
	temp, err := os.CreateTemp("", "agentstate-manifest-*")
	if err != nil {
		return fmt.Errorf("无法创建清单临时文件：%w", err)
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("无法写入清单临时文件：%w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("无法关闭清单临时文件：%w", err)
	}
	digest, err := upload(ctx, name, KindManifest)
	if err != nil {
		return fmt.Errorf("无法上传清单：%w", err)
	}
	if digest != want {
		return fmt.Errorf("清单上传返回的哈希 %q 与本地 %q 不一致", digest, want)
	}
	return nil
}
