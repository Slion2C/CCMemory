// Package promptattachments stores prompt images uploaded by the Hub UI. It is
// deliberately a small filesystem store: the Hub owns the bytes, and a Runner
// downloads them through an authenticated device route before writing them into
// its own session workspace.
package promptattachments

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"agentrepo/internal/platform/atomicfile"
)

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

const (
	// maxAttachmentNameBytes bounds the file name a Runner writes into its
	// workspace. Truncation happens on UTF-8 boundaries, so a shortened name is
	// always valid text.
	maxAttachmentNameBytes = 128

	// MaxAttachmentsPerSession and MaxSessionBytes bound one session's pending
	// prompt images. A browser keeps a handful in flight; the bound exists so a
	// client cannot fill the Hub data directory from one conversation.
	MaxAttachmentsPerSession = 64
	MaxSessionBytes          = 64 << 20

	// MaxAttachments and MaxTotalBytes bound the whole store across sessions.
	MaxAttachments = 2048
	MaxTotalBytes  = 1 << 30

	// DefaultTTL is how long an unused prompt image stays after upload: prompt
	// images are consumed within a conversation, so a week is already generous.
	DefaultTTL = 7 * 24 * time.Hour
)

type Attachment struct {
	SHA256     string    `json:"sha256"`
	Name       string    `json:"name"`
	MIME       string    `json:"mime"`
	Size       int64     `json:"size"`
	SessionKey string    `json:"sessionKey"`
	CreatedAt  time.Time `json:"createdAt"`
}

type Store struct {
	dir string
}

func New(dir string) *Store { return &Store{dir: dir} }

func (s *Store) Dir() string { return s.dir }

// objectDir holds the content-addressed bytes. Objects are shared across
// sessions: the same image uploaded in two conversations has one copy.
func (s *Store) objectDir() string { return filepath.Join(s.dir, "objects") }

func (s *Store) objectPath(sha string) string {
	return filepath.Join(s.objectDir(), sha)
}

// metaDir is the per-session metadata tree. Isolating by session keeps one
// session's upload from overwriting another session's name/ownership record for
// the same blob.
func (s *Store) metaDir() string { return filepath.Join(s.dir, "meta") }

func (s *Store) sessionMetaDir(sessionKey string) string {
	return filepath.Join(s.metaDir(), sessionDigest(sessionKey))
}

func (s *Store) metaPath(sessionKey, sha string) string {
	return filepath.Join(s.sessionMetaDir(sessionKey), sha+".json")
}

func sessionDigest(sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return hex.EncodeToString(sum[:])
}

// CleanName normalizes a client-supplied attachment filename into a safe local
// file name. It returns "" when no safe name can be derived; callers then use
// their own default. Empty names, "." and ".." and any path separator are
// rejected rather than reinterpreted, so traversal-shaped input never becomes a
// file path.
func CleanName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if strings.ContainsAny(name, `/\`) {
		return ""
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"|?*`, r) {
			return '-'
		}
		return r
	}, name)
	name = strings.TrimRight(name, ". ")
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return truncateAttachmentName(name)
}

// truncateAttachmentName caps a name at maxAttachmentNameBytes without splitting
// a UTF-8 rune. filepath.Ext treats a leading-dot name as all extension, so the
// extension split here only applies to a dot after the first byte; an absurdly
// long "extension" is treated as part of the body. This removes every negative
// slice bound the old byte-based implementation could hit.
func truncateAttachmentName(name string) string {
	if len(name) <= maxAttachmentNameBytes {
		return name
	}
	extension, base := "", name
	if index := strings.LastIndex(name, "."); index > 0 {
		extension, base = name[index:], name[:index]
	}
	if len(extension) > maxAttachmentNameBytes/2 {
		// An "extension" this long is not an extension; keep it in the body so it
		// is truncated like any other text.
		extension, base = "", name
	}
	limit := maxAttachmentNameBytes - len(extension)
	if limit <= 0 {
		extension, limit = "", maxAttachmentNameBytes
	}
	base = strings.TrimRight(truncateRunes(base, limit), ". ")
	if base == "" {
		// A name made only of dots/spaces after truncation has no usable body;
		// fall back rather than produce "." or an empty file name.
		return "attachment"
	}
	return base + extension
}

// truncateRunes returns the longest prefix of value no longer than maxBytes that
// ends on a UTF-8 boundary.
func truncateRunes(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// Put stores one image and returns its content-addressed metadata. The caller
// has already validated its MIME magic; this layer enforces size, names, quotas
// and the write order.
func (s *Store) Put(
	reader io.Reader,
	maxBytes int64,
	sessionKey, name, mime string,
) (Attachment, error) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return Attachment{}, errors.New("缺少会话")
	}
	name = CleanName(name)
	if name == "" {
		return Attachment{}, errors.New("文件名无效")
	}
	if err := os.MkdirAll(s.objectDir(), 0o700); err != nil {
		return Attachment{}, err
	}
	if err := os.MkdirAll(s.sessionMetaDir(sessionKey), 0o700); err != nil {
		return Attachment{}, err
	}
	tmp, err := os.CreateTemp(s.objectDir(), ".upload-*")
	if err != nil {
		return Attachment{}, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	hasher := sha256.New()
	limited := io.LimitReader(reader, maxBytes+1)
	size, err := io.Copy(io.MultiWriter(tmp, hasher), limited)
	if err != nil {
		_ = tmp.Close()
		return Attachment{}, err
	}
	if err := tmp.Close(); err != nil {
		return Attachment{}, err
	}
	if size > maxBytes {
		return Attachment{}, fmt.Errorf("图片超过 %d MiB 上限", maxBytes>>20)
	}
	if size == 0 {
		return Attachment{}, errors.New("图片为空")
	}
	sha := hex.EncodeToString(hasher.Sum(nil))
	attachment := Attachment{
		SHA256:     sha,
		Name:       name,
		MIME:       mime,
		Size:       size,
		SessionKey: sessionKey,
		CreatedAt:  time.Now().UTC(),
	}
	// A retry of a completed upload is a no-op: it must not consume quota or
	// rewrite metadata the first upload already owns. The object must still be
	// present, otherwise treat the retry as a fresh upload and restore it.
	if existing, err := s.Meta(sessionKey, sha); err == nil {
		if _, statErr := os.Stat(s.objectPath(sha)); statErr == nil {
			return existing, nil
		}
	}
	if err := s.checkQuota(sessionKey, size); err != nil {
		return Attachment{}, err
	}
	meta, err := json.Marshal(attachment)
	if err != nil {
		return Attachment{}, err
	}
	// Object first, metadata second. A crash between the two leaves an
	// unreferenced object that Cleanup collects, never metadata pointing at a
	// missing object.
	if _, err := os.Stat(s.objectPath(sha)); err != nil {
		if err := atomicfile.Replace(tmpName, s.objectPath(sha)); err != nil {
			return Attachment{}, err
		}
	}
	if err := atomicfile.Write(s.metaPath(sessionKey, sha), meta); err != nil {
		return Attachment{}, err
	}
	return attachment, nil
}

func (s *Store) checkQuota(sessionKey string, size int64) error {
	sessionCount, sessionBytes, err := s.sessionUsage(sessionKey)
	if err != nil {
		return err
	}
	if sessionCount >= MaxAttachmentsPerSession || sessionBytes+size > MaxSessionBytes {
		return fmt.Errorf("会话附件数量或总容量超过上限（%d 个 / %d MiB）", MaxAttachmentsPerSession, MaxSessionBytes>>20)
	}
	totalCount, totalBytes, err := s.totalUsage()
	if err != nil {
		return err
	}
	if totalCount >= MaxAttachments || totalBytes+size > MaxTotalBytes {
		return fmt.Errorf("Hub 提示词附件总容量超过上限（%d 个 / %d MiB）", MaxAttachments, MaxTotalBytes>>20)
	}
	return nil
}

func (s *Store) sessionUsage(sessionKey string) (int, int64, error) {
	return s.usage(filepath.Join(s.metaDir(), sessionDigest(sessionKey)))
}

func (s *Store) totalUsage() (int, int64, error) {
	return s.usage(s.metaDir())
}

// usage sums readable metadata below root. Unreadable metadata files are
// skipped: they cannot be served anyway and Cleanup removes them once stale.
func (s *Store) usage(root string) (int, int64, error) {
	var count int
	var bytes int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || !digestPattern.MatchString(strings.TrimSuffix(entry.Name(), ".json")) {
			return nil
		}
		attachment, err := readAttachment(path)
		if err != nil {
			return nil
		}
		count++
		bytes += attachment.Size
		return nil
	})
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	return count, bytes, err
}

func readAttachment(path string) (Attachment, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Attachment{}, err
	}
	var attachment Attachment
	if err := json.Unmarshal(raw, &attachment); err != nil {
		return Attachment{}, err
	}
	return attachment, nil
}

func (s *Store) Meta(sessionKey, sha string) (Attachment, error) {
	if !digestPattern.MatchString(sha) {
		return Attachment{}, errors.New("附件标识无效")
	}
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return Attachment{}, errors.New("缺少会话")
	}
	attachment, err := readAttachment(s.metaPath(sessionKey, sha))
	if err != nil {
		return Attachment{}, err
	}
	// The per-session path is authoritative, but re-check the record too: a
	// renamed or hand-copied metadata file must not widen access.
	if attachment.SHA256 != sha || attachment.SessionKey != sessionKey {
		return Attachment{}, os.ErrNotExist
	}
	return attachment, nil
}

func (s *Store) Open(sessionKey, sha string) (Attachment, io.ReadCloser, error) {
	attachment, err := s.Meta(sessionKey, sha)
	if err != nil {
		return Attachment{}, nil, err
	}
	file, err := os.Open(s.objectPath(sha))
	if err != nil {
		return Attachment{}, nil, err
	}
	// *os.File also satisfies io.ReadSeeker, which the authenticated streaming
	// download route needs.
	return attachment, file, nil
}

// CleanupResult counts what one cleanup pass removed.
type CleanupResult struct {
	Attachments int
	Objects     int
}

// Cleanup removes attachment metadata older than ttl and then every object no
// remaining metadata references. Objects are shared across sessions, so an
// object survives as long as any session still owns it; an unreferenced object
// younger than ttl is kept because it may be an upload between its object write
// and its metadata write.
func (s *Store) Cleanup(now time.Time, ttl time.Duration) (CleanupResult, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	var result CleanupResult
	referenced := map[string]bool{}

	sessionDirs, err := os.ReadDir(s.metaDir())
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	for _, sessionDir := range sessionDirs {
		if !sessionDir.IsDir() {
			continue
		}
		dir := filepath.Join(s.metaDir(), sessionDir.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			return result, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			name := entry.Name()
			sha := strings.TrimSuffix(name, ".json")
			if !digestPattern.MatchString(sha) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return result, err
			}
			if now.Sub(info.ModTime()) > ttl {
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					return result, err
				}
				result.Attachments++
				continue
			}
			referenced[sha] = true
		}
		// Drop a session directory once its last attachment expired.
		if remaining, err := os.ReadDir(dir); err == nil && len(remaining) == 0 {
			_ = os.Remove(dir)
		}
	}

	objects, err := os.ReadDir(s.objectDir())
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	for _, entry := range objects {
		if entry.IsDir() || !digestPattern.MatchString(entry.Name()) {
			continue
		}
		if referenced[entry.Name()] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return result, err
		}
		if now.Sub(info.ModTime()) <= ttl {
			// Possibly an upload between object write and metadata write.
			continue
		}
		if err := os.Remove(filepath.Join(s.objectDir(), entry.Name())); err != nil {
			return result, err
		}
		result.Objects++
	}
	return result, nil
}

// CleanupExpired runs Cleanup with the production default TTL.
func (s *Store) CleanupExpired(now time.Time) (CleanupResult, error) {
	return s.Cleanup(now, DefaultTTL)
}
