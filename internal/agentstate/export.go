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
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/sessions"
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
func (e *Engine) Export(ctx context.Context, session sessions.Session, upload UploadFunc) (ExportResult, error) {
	var result ExportResult
	if e.attachments.readOnly {
		// A restore/verify-only engine must never inspect the source home, hash
		// a source file or upload anything. Reject before Layout/Collect.
		return result, fmt.Errorf("%w：只读能力引擎不能导出原生状态包", ErrAttachmentReadOnly)
	}
	if upload == nil {
		return result, errors.New("未提供上传函数")
	}
	adapter, ok := e.For(session.Agent)
	if !ok {
		return result, fmt.Errorf("%w：%s", ErrUnsupportedAgent, session.Agent)
	}
	if opaque, isOpaque := adapter.(OpaquePackageAdapter); isOpaque {
		result, err := opaque.ExportPackage(ctx, session, upload)
		if err != nil {
			return ExportResult{}, err
		}
		if result.Manifest.Agent != session.Agent || result.Manifest.NativeSessionID != session.ID {
			return ExportResult{}, ManifestError("导出清单的会话身份与请求不匹配")
		}
		if err := e.ValidateManifest(result.Manifest); err != nil {
			return ExportResult{}, err
		}
		return result, nil
	}
	layout, err := adapter.Layout(session)
	if err != nil {
		return result, err
	}
	discoverer, canDiscover := adapter.(AttachmentDiscoverer)
	if e.attachments.enabled && canDiscover {
		// Collect may otherwise fail closed on a native reference the engine is
		// about to declare. The discovery pass below still fails closed for any
		// shape it cannot represent.
		layout.AttachmentsEnabled = true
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
	// Discovery runs before any version gate, upload or manifest publication. A
	// local reference with an unsupported shape must block the whole export even
	// if a later check would also have blocked it.
	var refs []AttachmentRefSource
	if e.attachments.enabled && canDiscover {
		refs, err = discoverer.DiscoverAttachments(ctx, layout, files)
		if err != nil {
			return result, err
		}
	}
	version, ok := highestVersion(scans)
	if !ok {
		return result, fmt.Errorf("%w：记录中没有版本信息", ErrCLIVersionUnsupported)
	}
	if !VersionInRange(adapter, version) {
		accepted := false
		if acceptor, ok := adapter.(interface {
			AcceptWriterVersion(string) bool
		}); ok {
			accepted = acceptor.AcceptWriterVersion(version.String())
		}
		if !accepted {
			return result, fmt.Errorf("%w：%s", ErrCLIVersionUnsupported, version)
		}
	}
	var sourceCWD string
	if len(refs) > 0 {
		withAttachments, ok := adapter.(AttachmentSourceCWD)
		if !ok {
			return result, fmt.Errorf("%w：适配器不支持声明的附件闭包", ErrAttachmentUnsupported)
		}
		mainLogical := ""
		for _, file := range files {
			if file.Kind == adapter.MainKind() {
				mainLogical = file.Logical
				break
			}
		}
		mainRefs := make([]AttachmentRefSource, 0, len(refs))
		for _, ref := range refs {
			if ref.Transcript == mainLogical {
				mainRefs = append(mainRefs, ref)
			}
		}
		sourceCWD, err = withAttachments.SourceCWDWithAttachments(scans, layout, runtime.GOOS, mainRefs)
	} else {
		sourceCWD, err = adapter.SourceCWD(scans, layout, runtime.GOOS)
	}
	if err != nil {
		return result, err
	}
	prepared, err := e.prepareAttachments(ctx, session.ID, adapter, files, refs)
	if err != nil {
		return result, err
	}
	defer prepared.cleanup()

	sort.Slice(files, func(i, j int) bool { return files[i].Logical < files[j].Logical })
	manifestFiles := make([]File, 0, len(files))
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		localDigest, err := HashFile(f.NativePath)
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

	// Attachment snapshots are uploaded only after every source was captured;
	// their bytes are exactly the snapshot bytes, not a reread of a mutable file.
	for _, file := range prepared.attachmentFiles() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		snapshot := prepared.objectSnapshots[file.Path]
		digest, err := upload(ctx, snapshot, KindAttachment)
		if err != nil {
			return result, fmt.Errorf("无法上传附件对象：%w", err)
		}
		if !validSHA256(digest) || digest != file.SHA256 {
			return result, fmt.Errorf("附件上传返回的哈希与快照不一致")
		}
		manifestFiles = append(manifestFiles, file)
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
		digest, err := HashFile(f.NativePath)
		if err != nil || digest != manifestFiles[i].SHA256 {
			return result, fmt.Errorf("%w：%s", ErrSourceChanged, f.Logical)
		}
	}
	if err := prepared.recheck(ctx, e.attachments); err != nil {
		return result, err
	}
	manifest := Manifest{
		Format:           ManifestFormat,
		Agent:            session.Agent,
		CLIVersion:       version.String(),
		NativeSessionID:  session.ID,
		SessionKey:       sessions.Key(session.Agent, session.ID),
		SourceOS:         runtime.GOOS,
		SourceCWD:        sourceCWD,
		SourceProjectDir: layout.ProjectDir,
		AgentData:        agentData,
		Files:            manifestFiles,
		CreatedAt:        time.Now().UTC(),
	}
	if len(prepared.objects) > 0 {
		manifest.Format = ManifestFormatV2
		manifest.Attachments = make([]Attachment, 0, len(prepared.objects))
		for _, object := range prepared.objects {
			manifest.Attachments = append(manifest.Attachments, Attachment{
				Path:   object.Path,
				Kind:   object.Kind,
				MIME:   object.MIME,
				Size:   object.Size,
				SHA256: object.SHA256,
			})
		}
		manifest.References = prepared.refs
	}
	manifestJSON, err := e.MarshalManifest(manifest)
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

func IsCredentialName(name string) bool {
	return credentialNames[strings.ToLower(name)]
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
		line, err := ReadLine(reader)
		if errors.Is(err, io.EOF) {
			return scan, nil
		}
		if err != nil {
			return scan, err
		}
		payload, _ := SplitTerminator(line)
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
