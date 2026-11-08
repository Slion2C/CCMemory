package agentstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Attachment closure v2 policy defaults. A policy that is not Disabled must
// name at least one allowed root; there is no implicit use of the user home.
const (
	DefaultMaxAttachments          = 64
	DefaultMaxAttachmentTotalBytes = int64(64 << 20)
	DefaultMaxAttachmentFileBytes  = int64(16 << 20)
	DefaultMaxAttachmentDepth      = 16

	// AttachmentNamespace is the only directory below an adapter's target root
	// that may receive an attachment. A native auth path can never be a
	// destination because the manifest path must start with this segment.
	AttachmentNamespace = "attachments"
)

// AttachmentPolicy opts an Engine into the v2 attachment closure. The zero
// value is invalid: a mutable/export engine must name at least one explicit
// allowed root, and every other zero field takes its documented default.
// Set Disabled for the existing v1, default-deny engine, or ReadOnly for a
// restore/verify-only engine that needs no roots and can never export.
type AttachmentPolicy struct {
	// Disabled keeps the engine on the v1 manifest and default-deny audit.
	Disabled bool
	// ReadOnly constructs a restore/verify-only capability. It validates and
	// applies v2 manifests and CAS objects but Export is rejected before any
	// source path is read. AllowedRoots is optional in this mode; there is no
	// implicit home root.
	ReadOnly bool
	// AllowedRoots are the only directories a declared local attachment may
	// resolve into. They must be absolute; symlinks in a root are resolved when
	// the engine is constructed. Required unless ReadOnly is set.
	AllowedRoots []string
	// MaxCount bounds both declared references and distinct attachment objects.
	MaxCount int
	// MaxTotalBytes bounds the sum of the distinct attachment object sizes.
	MaxTotalBytes int64
	// MaxFileBytes bounds one attachment object.
	MaxFileBytes int64
	// MaxDepth bounds the number of path elements below the matched root.
	MaxDepth int
}

type attachmentPolicy struct {
	enabled       bool
	readOnly      bool
	roots         []string
	maxCount      int
	maxTotalBytes int64
	maxFileBytes  int64
	maxDepth      int
}

func resolveAttachmentPolicy(policy AttachmentPolicy) (attachmentPolicy, error) {
	var out attachmentPolicy
	if policy.Disabled {
		return out, nil
	}
	if !policy.ReadOnly && len(policy.AllowedRoots) == 0 {
		return out, fmt.Errorf("%w：必须显式配置允许的根目录", ErrAttachmentPolicy)
	}
	if policy.MaxCount < 0 || policy.MaxTotalBytes < 0 || policy.MaxFileBytes < 0 || policy.MaxDepth < 0 {
		return out, fmt.Errorf("%w：上限不能为负数", ErrAttachmentPolicy)
	}
	out.enabled = true
	out.readOnly = policy.ReadOnly
	out.maxCount = policy.MaxCount
	if out.maxCount == 0 {
		out.maxCount = DefaultMaxAttachments
	}
	out.maxTotalBytes = policy.MaxTotalBytes
	if out.maxTotalBytes == 0 {
		out.maxTotalBytes = DefaultMaxAttachmentTotalBytes
	}
	out.maxFileBytes = policy.MaxFileBytes
	if out.maxFileBytes == 0 {
		out.maxFileBytes = DefaultMaxAttachmentFileBytes
	}
	if out.maxFileBytes > out.maxTotalBytes {
		return out, fmt.Errorf("%w：单文件上限不能超过总量上限", ErrAttachmentPolicy)
	}
	out.maxDepth = policy.MaxDepth
	if out.maxDepth == 0 {
		out.maxDepth = DefaultMaxAttachmentDepth
	}
	for _, raw := range policy.AllowedRoots {
		root := strings.TrimSpace(raw)
		if root == "" || !filepath.IsAbs(root) {
			return out, fmt.Errorf("%w：允许的根目录必须是绝对路径", ErrAttachmentPolicy)
		}
		root = filepath.Clean(root)
		if isVolumeRoot(root) {
			return out, fmt.Errorf("%w：允许的根目录不能是卷根", ErrAttachmentPolicy)
		}
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		duplicate := false
		for _, existing := range out.roots {
			if sameAttachmentPath(existing, root) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			out.roots = append(out.roots, root)
		}
	}
	if len(out.roots) == 0 && !out.readOnly {
		return out, fmt.Errorf("%w：必须显式配置允许的根目录", ErrAttachmentPolicy)
	}
	return out, nil
}

func isVolumeRoot(path string) bool {
	return filepath.Dir(path) == path
}

// checkAttachmentPath validates a declared native path without opening it. It
// rejects relative, escaping, linked, credential-adjacent and non-regular
// paths, and returns the canonical path, its raw absolute spelling and the
// Lstat identity of the canonical file.
func (p attachmentPolicy) checkAttachmentPath(raw string) (resolved, absolute string, info os.FileInfo, err error) {
	if !p.enabled {
		return "", "", nil, fmt.Errorf("%w：引擎未启用附件闭包", ErrAttachmentPolicy)
	}
	if p.readOnly {
		return "", "", nil, fmt.Errorf("%w：只读能力引擎不能读取源附件", ErrAttachmentReadOnly)
	}
	if strings.TrimSpace(raw) == "" || !filepath.IsAbs(raw) {
		return "", "", nil, fmt.Errorf("%w：附件路径必须是绝对路径", ErrAttachmentPolicy)
	}
	absolute = filepath.Clean(raw)
	resolved, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", "", nil, fmt.Errorf("%w：无法解析附件路径", ErrAttachmentMissing)
	}
	root := ""
	for _, candidate := range p.roots {
		if attachmentWithin(candidate, resolved) {
			root = candidate
			break
		}
	}
	if root == "" {
		return "", "", nil, fmt.Errorf("%w：附件不在允许的根目录内", ErrAttachmentPolicy)
	}
	rel, err := attachmentRel(root, resolved)
	if err != nil || rel == "." {
		return "", "", nil, fmt.Errorf("%w：附件路径无效", ErrAttachmentPolicy)
	}
	if linkInResolvedPath(root, rel) {
		// A link or reparse point below the root could redirect a later read.
		// It is always rejected, not only when it escapes the root.
		return "", "", nil, fmt.Errorf("%w：附件路径包含符号链接或重解析点", ErrAttachmentPolicy)
	}
	if depth := 1 + strings.Count(rel, string(filepath.Separator)); depth > p.maxDepth {
		return "", "", nil, fmt.Errorf("%w：附件路径层级超过上限", ErrAttachmentPolicy)
	}
	if hasCredentialAncestor(resolved) {
		return "", "", nil, fmt.Errorf("%w：附件路径指向凭据位置", ErrAttachmentPolicy)
	}
	info, err = os.Lstat(resolved)
	if err != nil {
		return "", "", nil, fmt.Errorf("%w：无法读取附件", ErrAttachmentMissing)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", "", nil, fmt.Errorf("%w：附件不是普通文件", ErrAttachmentPolicy)
	}
	return resolved, absolute, info, nil
}

// linkInResolvedPath reports whether any component from root down to the
// canonical file is a symbolic link. The root itself is already canonical.
func linkInResolvedPath(root, rel string) bool {
	current := root
	for _, segment := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, segment)
		info, err := os.Lstat(current)
		if err != nil {
			return true
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func sameAttachmentPath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// attachmentWithin is a case-aware containment check for the host OS.
func attachmentWithin(root, path string) bool {
	rel, err := attachmentRel(root, path)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// attachmentRel computes a relative path with host-appropriate case folding.
// Windows paths are case-insensitive, but filepath.Rel compares ordinary
// components case-sensitively.
func attachmentRel(root, path string) (string, error) {
	if runtime.GOOS == "windows" {
		return filepath.Rel(strings.ToLower(root), strings.ToLower(path))
	}
	return filepath.Rel(root, path)
}

// Credential locations are never opened, hashed or copied. The list covers the
// explicit agent-relevant locations plus the common cloud/SSH roots. Directory
// ancestors are checked on the resolved path, so a link cannot hide them.
var attachmentBlockedDirs = map[string]bool{
	".ssh":    true,
	".aws":    true,
	".azure":  true,
	".kube":   true,
	".gnupg":  true,
	".claude": true,
	".codex":  true,
}

var attachmentBlockedNames = map[string]bool{
	".credentials.json":   true,
	"credentials.json":    true,
	"credentials":         true,
	"auth.json":           true,
	"settings.json":       true,
	"settings.local.json": true,
	".env":                true,
	".claude.json":        true,
	".netrc":              true,
	".npmrc":              true,
	".pypirc":             true,
	"id_rsa":              true,
	"id_ecdsa":            true,
	"id_ed25519":          true,
	"id_dsa":              true,
}

func segmentFold(segment string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(segment)
	}
	return segment
}

func hasCredentialAncestor(path string) bool {
	volume := filepath.VolumeName(path)
	rest := strings.TrimPrefix(path, volume)
	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return true
	}
	for i, segment := range parts {
		segment = segmentFold(segment)
		if attachmentBlockedDirs[segment] {
			return true
		}
		if segment == "gcloud" && i > 0 && segmentFold(parts[i-1]) == ".config" {
			return true
		}
	}
	return attachmentBlockedNames[segmentFold(parts[len(parts)-1])]
}

// attachmentSource is one physical source file captured in a single streaming
// pass. Digest addresses the exact snapshot bytes that will be uploaded.
type attachmentSource struct {
	Native   string // canonical source path, never written to the manifest
	Raw      string // declared absolute spelling, rechecked before publishing
	Size     int64
	ModTime  time.Time
	Info     os.FileInfo
	Digest   string
	Snapshot string
	MIME     string
	Ext      string // canonical extension derived from MIME
}

// snapshotAttachment copies the actual attachment bytes and hashes them in the
// same pass, while proving that the opened handle is the file Lstat named and
// that neither the file nor its path changed during the read.
func (p attachmentPolicy) snapshotAttachment(ctx context.Context, raw string) (*attachmentSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, absolute, before, err := p.checkAttachmentPath(raw)
	if err != nil {
		return nil, err
	}
	mime, ext, ok := attachmentMIME(resolved)
	if !ok {
		return nil, fmt.Errorf("%w：未知的附件扩展名", ErrAttachmentUnsupported)
	}
	if before.Size() > p.maxFileBytes {
		return nil, fmt.Errorf("%w：单个附件超过上限", ErrAttachmentTooLarge)
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("%w：无法打开附件", ErrAttachmentMissing)
	}
	defer file.Close()
	handle, err := file.Stat()
	if err != nil || !os.SameFile(before, handle) {
		return nil, fmt.Errorf("%w：附件在检查后发生变化", ErrAttachmentChanged)
	}
	if links, err := fileLinkCount(file); err == nil && links > 1 {
		// The bytes are reachable through another name; we cannot prove that
		// the other name is inside an allowed root, so fail closed.
		return nil, fmt.Errorf("%w：附件存在硬链接", ErrAttachmentPolicy)
	}
	temp, err := os.CreateTemp("", "agentrepo-attachment-*")
	if err != nil {
		return nil, fmt.Errorf("无法创建附件暂存文件：%w", err)
	}
	tempName := temp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()

	hasher := sha256.New()
	var total int64
	buf := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > p.maxFileBytes {
				return nil, fmt.Errorf("%w：单个附件超过上限", ErrAttachmentTooLarge)
			}
			if _, err := hasher.Write(buf[:n]); err != nil {
				return nil, fmt.Errorf("无法计算附件哈希：%w", err)
			}
			if _, err := temp.Write(buf[:n]); err != nil {
				return nil, fmt.Errorf("无法写入附件暂存文件：%w", err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("%w：无法读取附件", ErrAttachmentMissing)
		}
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(after, before) || after.Size() != total || !after.ModTime().Equal(before.ModTime()) {
		return nil, fmt.Errorf("%w：附件在读取期间发生变化", ErrAttachmentChanged)
	}
	current, err := os.Lstat(resolved)
	if err != nil || !os.SameFile(current, after) || current.Size() != total || !current.ModTime().Equal(before.ModTime()) {
		return nil, fmt.Errorf("%w：附件在读取期间发生变化", ErrAttachmentChanged)
	}
	if err := temp.Sync(); err != nil {
		return nil, fmt.Errorf("无法刷新附件暂存文件：%w", err)
	}
	if err := temp.Close(); err != nil {
		return nil, fmt.Errorf("无法关闭附件暂存文件：%w", err)
	}
	keep = true
	return &attachmentSource{
		Native:   resolved,
		Raw:      absolute,
		Size:     total,
		ModTime:  before.ModTime(),
		Info:     before,
		Digest:   hex.EncodeToString(hasher.Sum(nil)),
		Snapshot: tempName,
		MIME:     mime,
		Ext:      ext,
	}, nil
}

// recheckAttachmentSource proves the source still has the snapshot bytes before
// the manifest is published. A mixed snapshot is never uploaded.
func (p attachmentPolicy) recheckAttachmentSource(ctx context.Context, source *attachmentSource) error {
	resolved, err := filepath.EvalSymlinks(source.Raw)
	if err != nil || !sameAttachmentPath(resolved, source.Native) {
		return fmt.Errorf("%w：附件路径在导出期间发生变化", ErrAttachmentChanged)
	}
	info, err := os.Lstat(source.Native)
	if err != nil || !os.SameFile(info, source.Info) || info.Size() != source.Size || !info.ModTime().Equal(source.ModTime) {
		return fmt.Errorf("%w：附件在导出期间发生变化", ErrAttachmentChanged)
	}
	file, err := os.Open(source.Native)
	if err != nil {
		return fmt.Errorf("%w：附件在导出期间无法读取", ErrAttachmentChanged)
	}
	defer file.Close()
	handle, err := file.Stat()
	if err != nil || !os.SameFile(handle, info) {
		return fmt.Errorf("%w：附件在导出期间发生变化", ErrAttachmentChanged)
	}
	hasher := sha256.New()
	buf := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			if _, err := hasher.Write(buf[:n]); err != nil {
				return fmt.Errorf("无法计算附件哈希：%w", err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("%w：附件在导出期间无法读取", ErrAttachmentChanged)
		}
	}
	if hex.EncodeToString(hasher.Sum(nil)) != source.Digest {
		return fmt.Errorf("%w：附件内容在导出期间发生变化", ErrAttachmentChanged)
	}
	return nil
}

// attachmentMIME maps a native extension to the declared MIME type and the
// canonical extension stored in the package. Unknown extensions fail closed.
func attachmentMIME(path string) (mime, canonicalExt string, ok bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", "png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", "jpg", true
	case ".gif":
		return "image/gif", "gif", true
	case ".webp":
		return "image/webp", "webp", true
	case ".wav":
		return "audio/wav", "wav", true
	case ".mp3":
		return "audio/mpeg", "mp3", true
	case ".m4a":
		return "audio/mp4", "m4a", true
	case ".ogg", ".oga":
		return "audio/ogg", "ogg", true
	case ".flac":
		return "audio/flac", "flac", true
	case ".aac":
		return "audio/aac", "aac", true
	}
	return "", "", false
}

// attachmentKind reports the native content kind a MIME type belongs to.
func attachmentKind(mime string) (string, bool) {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image", true
	case strings.HasPrefix(mime, "audio/"):
		return "audio", true
	}
	return "", false
}

func canonicalAttachmentExt(mime string) (string, bool) {
	switch mime {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpg", true
	case "image/gif":
		return "gif", true
	case "image/webp":
		return "webp", true
	case "audio/wav":
		return "wav", true
	case "audio/mpeg":
		return "mp3", true
	case "audio/mp4":
		return "m4a", true
	case "audio/ogg":
		return "ogg", true
	case "audio/flac":
		return "flac", true
	case "audio/aac":
		return "aac", true
	}
	return "", false
}

func attachmentLogicalPath(sessionID, digest, canonicalExt string) string {
	return AttachmentNamespace + "/" + sessionID + "/" + digest + "." + canonicalExt
}

// AttachmentRewritesFor maps each transcript logical path to the exact
// reference rewrites a restore must perform. targetRoot is the adapter's target
// root: every attachment destination is built below it, never outside it.
func AttachmentRewritesFor(m Manifest, targetRoot string) (map[string][]AttachmentRewrite, error) {
	if len(m.Attachments) == 0 && len(m.References) == 0 {
		return nil, nil
	}
	targets := make(map[string]string, len(m.Attachments))
	for _, a := range m.Attachments {
		if err := ValidateLogicalPath(a.Path); err != nil {
			return nil, err
		}
		target := filepath.Join(targetRoot, filepath.FromSlash(a.Path))
		if !attachmentWithin(targetRoot, target) || target == targetRoot {
			return nil, fmt.Errorf("%w：附件目标路径越界", ErrUnsafePath)
		}
		targets[a.Path] = target
	}
	out := make(map[string][]AttachmentRewrite)
	for _, ref := range m.References {
		target, ok := targets[ref.Attachment]
		if !ok {
			return nil, ManifestError("引用指向未声明的附件")
		}
		out[ref.Transcript] = append(out[ref.Transcript], AttachmentRewrite{
			Record:      ref.Record,
			Pointer:     ref.Pointer,
			SourceValue: ref.Value,
			TargetValue: target,
		})
	}
	return out, nil
}

// AttachmentByPath returns the declared attachment for a logical path.
func AttachmentByPath(m Manifest, path string) (Attachment, bool) {
	for _, a := range m.Attachments {
		if a.Path == path {
			return a, true
		}
	}
	return Attachment{}, false
}
