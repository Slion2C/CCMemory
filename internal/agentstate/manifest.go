package agentstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/sessions"
)

// Upload kinds. They double as the Hub blob kind and must match
// ^[a-z0-9][a-z0-9-]{0,63}$.
const (
	KindTranscript         = "transcript"
	KindSubagentTranscript = "subagent-transcript"
	KindSubagentMeta       = "subagent-meta"
	KindToolResult         = "tool-result"
	KindCompanion          = "companion"
	KindManifest           = "session-manifest"
	// KindAttachment is only valid in a v2 manifest. It never appears in the
	// adapter file-kind map, so a v1 reader rejects it instead of ignoring it.
	KindAttachment = "attachment"
	// KindOpaque is emitted only by an OpaquePackageAdapter through its own
	// FileKinds map. The global FileKinds map stays transcript-only.
	KindOpaque = "opaque-package"
)

var FileKinds = map[string]bool{
	KindTranscript:         true,
	KindSubagentTranscript: true,
	KindSubagentMeta:       true,
	KindToolResult:         true,
	KindCompanion:          true,
}

var supportedOS = map[string]bool{"windows": true, "linux": true, "darwin": true}

// File is one native file in the package. Path is relative to the Claude home
// and always slash-separated, so the manifest is portable.
type File struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256"`
}

// Attachment is one declared external attachment object in a v2 manifest. Path
// is a stable logical target path below the adapter's target root; the native
// source path is deliberately absent so the manifest is portable and the wire
// value never names a private source file.
type Attachment struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"` // image or audio
	MIME   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// AttachmentReference is one explicitly declared rewrite of a native record's
// string value. Record is the zero-based physical line index inside the
// transcript named by Transcript; Pointer is an RFC 6901 JSON pointer to the
// exact string node relative to the record object; Value is the source string
// that the rewrite must match. Only these values are ever rewritten.
type AttachmentReference struct {
	Transcript string `json:"transcript"`
	Record     int    `json:"record"`
	Pointer    string `json:"pointer"`
	Value      string `json:"value"`
	Attachment string `json:"attachment"`
}

// Manifest is the explicit inventory of a native session package. It carries
// no credentials and no path outside the session's own project subtree.
type Manifest struct {
	Workspace        *sessions.WorkspaceCheckpoint `json:"workspace,omitempty"`
	Format           string                        `json:"format"`
	Agent            string                        `json:"agent"`
	CLIVersion       string                        `json:"cliVersion"`
	NativeSessionID  string                        `json:"nativeSessionId"`
	SessionKey       string                        `json:"sessionKey"`
	SourceOS         string                        `json:"sourceOs"`
	SourceCWD        string                        `json:"sourceCwd"`
	SourceProjectDir string                        `json:"sourceProjectDir"`
	// AgentData is the Agent adapter's own payload: state the engine does not
	// interpret, such as Codex model settings. It is versioned by the adapter,
	// capped at maxAgentDataBytes and compacted before hashing.
	AgentData json.RawMessage `json:"agentData,omitempty"`
	Files     []File          `json:"files"`
	// Attachments and References exist only in a v2 manifest. They are omitted
	// from v1, so its bytes, digest and replay stay identical.
	Attachments []Attachment          `json:"attachments,omitempty"`
	References  []AttachmentReference `json:"references,omitempty"`
	CreatedAt   time.Time             `json:"createdAt"`
}

// ValidateManifest checks every invariant a restore relies on. It must run on
// bytes that crossed a process or machine boundary, so it treats the manifest
// as untrusted input.
func (e *Engine) ValidateManifest(m Manifest) error {
	switch m.Format {
	case ManifestFormat:
	case ManifestFormatV2:
		if !e.AttachmentsEnabled() {
			return fmt.Errorf("%w：需要启用附件闭包能力", ErrUnsupportedManifestFormat)
		}
	default:
		if strings.HasPrefix(m.Format, "agentrepo.native-state/") {
			return fmt.Errorf("%w：%s", ErrUnsupportedManifestFormat, m.Format)
		}
		return ManifestError("不支持的清单格式 %q", m.Format)
	}
	adapter, ok := e.For(m.Agent)
	if !ok {
		return fmt.Errorf("%w：Agent 为 %q", ErrUnsupportedAgent, m.Agent)
	}
	if !sessions.ValidSessionIDFor(adapter, m.NativeSessionID) {
		return ManifestError("原生会话 ID 格式无效：%s", m.NativeSessionID)
	}
	if m.SessionKey != sessions.Key(m.Agent, m.NativeSessionID) {
		return ManifestError("会话键与原生会话 ID 不匹配")
	}
	if !supportedOS[m.SourceOS] {
		return ManifestError("源操作系统为 %q", m.SourceOS)
	}
	if m.SourceCWD == "" {
		return ManifestError("缺少源工作目录")
	}
	if err := adapter.ValidateManifest(m); err != nil {
		return err
	}
	version, ok := ParseVersion(m.CLIVersion)
	if !ok {
		return ManifestError("无法解析 CLI 版本 %q", m.CLIVersion)
	}
	if !VersionInRange(adapter, version) {
		accepted := false
		if acceptor, ok := adapter.(interface {
			AcceptWriterVersion(string) bool
		}); ok {
			accepted = acceptor.AcceptWriterVersion(m.CLIVersion)
		}
		if !accepted {
			return fmt.Errorf("%w：%s", ErrCLIVersionUnsupported, m.CLIVersion)
		}
	}
	if len(m.AgentData) > MaxAgentDataBytes {
		return ManifestError("agentData 超过 %d 字节上限", MaxAgentDataBytes)
	}
	if len(m.AgentData) > 0 && !json.Valid(m.AgentData) {
		return ManifestError("agentData 不是合法 JSON")
	}
	if err := adapter.ValidateData(m.AgentData); err != nil {
		return err
	}
	if len(m.Files) == 0 {
		return ManifestError("清单没有任何文件")
	}

	kinds := adapter.FileKinds()
	if _, isOpaque := adapter.(OpaquePackageAdapter); isOpaque {
		if m.Format != ManifestFormat || len(m.Attachments) != 0 || len(m.References) != 0 {
			return ManifestError("不透明状态包不支持附件闭包")
		}
		if len(m.Files) != 1 {
			return ManifestError("不透明状态包必须恰好包含一个文件，实际 %d 个", len(m.Files))
		}
		f := m.Files[0]
		if err := ValidateLogicalPath(f.Path); err != nil {
			return err
		}
		if f.Kind != KindOpaque {
			return ManifestError("不透明状态包文件类型必须为 %q，实际 %q", KindOpaque, f.Kind)
		}
		if !kinds[f.Kind] {
			return ManifestError("未知的文件类型 %q", f.Kind)
		}
		if !validSHA256(f.SHA256) {
			return ManifestError("%s 的哈希无效", f.Path)
		}
		return adapter.ValidateFile(m, f)
	}

	mainKind := adapter.MainKind()
	seen := make(map[string]bool, len(m.Files))
	attachmentFiles := make(map[string]File)
	mainFiles := 0
	for _, f := range m.Files {
		if err := ValidateLogicalPath(f.Path); err != nil {
			return err
		}
		if f.Kind == KindAttachment {
			if m.Format != ManifestFormatV2 {
				return ManifestError("v1 清单不能包含附件文件 %s", f.Path)
			}
			if seen[f.Path] {
				return ManifestError("重复的文件路径 %s", f.Path)
			}
			seen[f.Path] = true
			attachmentFiles[f.Path] = f
			continue
		}
		if f.Kind == KindOpaque || !kinds[f.Kind] {
			return ManifestError("未知的文件类型 %q", f.Kind)
		}
		if !validSHA256(f.SHA256) {
			return ManifestError("%s 的哈希无效", f.Path)
		}
		if seen[f.Path] {
			return ManifestError("重复的文件路径 %s", f.Path)
		}
		seen[f.Path] = true
		if err := adapter.ValidateFile(m, f); err != nil {
			return err
		}
		if f.Kind == mainKind {
			mainFiles++
		}
	}
	if mainFiles != 1 {
		return ManifestError("清单必须恰好包含一个主记录，实际 %d 个", mainFiles)
	}
	if m.Format == ManifestFormatV2 {
		return e.validateAttachmentClosure(m, adapter, attachmentFiles)
	}
	if len(m.Attachments) != 0 || len(m.References) != 0 {
		return ManifestError("v1 清单不能声明附件闭包")
	}
	return nil
}

// validateAttachmentClosure checks the v2 attachment objects and the explicit
// reference-rewrite table against the local policy and the adapter's rewritable
// transcript kinds. It never resolves a source path: the manifest only carries
// portable target-relative paths.
func (e *Engine) validateAttachmentClosure(m Manifest, adapter Adapter, attachmentFiles map[string]File) error {
	policy := e.attachments
	if !policy.enabled {
		return fmt.Errorf("%w：需要启用附件闭包能力", ErrUnsupportedManifestFormat)
	}
	if len(m.Attachments) == 0 || len(m.References) == 0 {
		return ManifestError("v2 清单必须声明附件对象与引用表")
	}
	if len(m.Attachments) > policy.maxCount || len(m.References) > policy.maxCount {
		return fmt.Errorf("%w：附件数量超过上限", ErrAttachmentPolicy)
	}
	allowedKinds := adapter.FileKinds()
	kinds := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		if f.Kind != KindAttachment {
			kinds[f.Path] = f.Kind
		}
	}
	objects := make(map[string]Attachment, len(m.Attachments))
	var total int64
	for _, a := range m.Attachments {
		if err := ValidateLogicalPath(a.Path); err != nil {
			return err
		}
		if _, exists := objects[a.Path]; exists {
			return ManifestError("重复的附件路径 %s", a.Path)
		}
		objects[a.Path] = a
		kind, ok := attachmentKind(a.MIME)
		if !ok || kind != a.Kind {
			return ManifestError("附件 %s 的 MIME 与类型不一致", a.Path)
		}
		ext, ok := canonicalAttachmentExt(a.MIME)
		if !ok {
			return ManifestError("附件 %s 的 MIME 不受支持", a.Path)
		}
		prefix := AttachmentNamespace + "/" + m.NativeSessionID + "/"
		base, ok := strings.CutPrefix(a.Path, prefix)
		if !ok {
			return ManifestError("附件路径 %s 不在附件命名空间内", a.Path)
		}
		if base != a.SHA256+"."+ext || !validSHA256(a.SHA256) {
			return ManifestError("附件路径 %s 与哈希或扩展名不一致", a.Path)
		}
		if a.Size < 0 || a.Size > policy.maxFileBytes {
			return fmt.Errorf("%w：单个附件超过上限", ErrAttachmentTooLarge)
		}
		total += a.Size
		if total > policy.maxTotalBytes {
			return fmt.Errorf("%w：附件总量超过上限", ErrAttachmentTooLarge)
		}
		file, ok := attachmentFiles[a.Path]
		if !ok {
			return ManifestError("附件对象 %s 没有对应的文件条目", a.Path)
		}
		if file.Kind != KindAttachment || file.SHA256 != a.SHA256 {
			return ManifestError("附件文件条目 %s 与声明不一致", a.Path)
		}
	}
	for path, file := range attachmentFiles {
		if _, ok := objects[path]; !ok {
			return ManifestError("未声明的附件文件 %s", path)
		}
		if file.SHA256 != objects[path].SHA256 {
			return ManifestError("附件文件条目 %s 与声明不一致", path)
		}
	}
	referenced := make(map[string]bool, len(objects))
	type referenceKey struct {
		transcript string
		record     int
		pointer    string
	}
	seenRefs := make(map[referenceKey]bool, len(m.References))
	for _, ref := range m.References {
		if _, ok := objects[ref.Attachment]; !ok {
			return ManifestError("引用指向未声明的附件 %s", ref.Attachment)
		}
		kind, ok := kinds[ref.Transcript]
		if !ok || !adapter.Transforms(kind) {
			return ManifestError("引用的转录 %s 不在可重写文件内", ref.Transcript)
		}
		if !allowedKinds[kind] {
			return ManifestError("引用的转录 %s 类型未知", ref.Transcript)
		}
		if ref.Record < 0 {
			return ManifestError("附件引用的记录序号无效")
		}
		if err := ValidateJSONPointer(ref.Pointer); err != nil {
			return ManifestError("附件引用的 JSON 指针无效：%s", ref.Pointer)
		}
		if ref.Value == "" {
			return ManifestError("附件引用的源值不能为空")
		}
		key := referenceKey{transcript: ref.Transcript, record: ref.Record, pointer: ref.Pointer}
		if seenRefs[key] {
			return ManifestError("重复的附件引用")
		}
		seenRefs[key] = true
		referenced[ref.Attachment] = true
	}
	for path := range objects {
		if !referenced[path] {
			return ManifestError("附件对象 %s 没有任何引用", path)
		}
	}
	return nil
}

// cutProjectPrefix strips projects/<projectDir>/ from a logical path. Windows
// is case-insensitive, so a Windows manifest may spell that segment in any
// case; the session ID and companion path that follow stay exact.
func CutProjectPrefix(path, projectDir, sourceOS string) (string, bool) {
	prefix := "projects/" + projectDir + "/"
	if rest, ok := strings.CutPrefix(path, prefix); ok {
		return rest, true
	}
	if sourceOS != "windows" || len(path) < len(prefix) {
		return "", false
	}
	if !strings.EqualFold(path[:len(prefix)], prefix) {
		return "", false
	}
	return path[len(prefix):], true
}

func ManifestError(format string, args ...any) error {
	return fmt.Errorf("%w：%s", ErrInvalidManifest, fmt.Sprintf(format, args...))
}

// validateLogicalPath rejects anything that could escape the Claude home or
// mean a different file on another platform.
func ValidateLogicalPath(path string) error {
	if path == "" {
		return ManifestError("文件路径为空")
	}
	if strings.ContainsAny(path, "\\\x00:") {
		return ManifestError("文件路径含非法字符：%s", path)
	}
	if strings.HasPrefix(path, "/") {
		return ManifestError("文件路径不能是绝对路径：%s", path)
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return ManifestError("文件路径含空段或相对段：%s", path)
		}
	}
	return nil
}

// MarshalManifest renders the canonical bytes used as the manifest's content
// address. Files are sorted, so a given manifest serializes identically no
// matter what order its files arrived in.
func (e *Engine) MarshalManifest(m Manifest) ([]byte, error) {
	if err := e.ValidateManifest(m); err != nil {
		return nil, err
	}
	sorted := m
	sorted.Files = append([]File(nil), m.Files...)
	if len(sorted.Attachments) > 0 {
		sorted.Attachments = append([]Attachment(nil), m.Attachments...)
		sort.Slice(sorted.Attachments, func(i, j int) bool { return sorted.Attachments[i].Path < sorted.Attachments[j].Path })
	}
	if len(sorted.References) > 0 {
		sorted.References = append([]AttachmentReference(nil), m.References...)
		sort.Slice(sorted.References, func(i, j int) bool {
			a, b := sorted.References[i], sorted.References[j]
			if a.Transcript != b.Transcript {
				return a.Transcript < b.Transcript
			}
			if a.Record != b.Record {
				return a.Record < b.Record
			}
			return a.Pointer < b.Pointer
		})
	}
	if len(sorted.AgentData) > 0 {
		var compact bytes.Buffer
		if err := json.Compact(&compact, sorted.AgentData); err != nil {
			return nil, ManifestError("agentData 不是合法 JSON")
		}
		sorted.AgentData = compact.Bytes()
	}
	sort.Slice(sorted.Files, func(i, j int) bool { return sorted.Files[i].Path < sorted.Files[j].Path })
	data, err := json.MarshalIndent(sorted, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("无法序列化原生状态包清单：%w", err)
	}
	return append(data, '\n'), nil
}

// ReadManifest parses and validates manifest bytes from storage. Unknown
// fields are rejected, so a reader can never silently ignore a newer v2 field
// or an unknown file kind.
func (e *Engine) ReadManifest(data []byte) (Manifest, error) {
	var m Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("%w：%v", ErrInvalidManifest, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("%w：清单后有多余数据", ErrInvalidManifest)
	}
	if err := e.ValidateManifest(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}
