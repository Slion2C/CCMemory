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
)

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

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

func (s *Store) objectPath(sha string) string {
	return filepath.Join(s.dir, sha)
}

func (s *Store) metaPath(sha string) string {
	return filepath.Join(s.dir, sha+".json")
}

// Put stores one image and returns its content-addressed metadata. The caller
// has already validated its MIME magic; this layer enforces size and names.
func (s *Store) Put(
	reader io.Reader,
	maxBytes int64,
	sessionKey, name, mime string,
) (Attachment, error) {
	if strings.TrimSpace(sessionKey) == "" {
		return Attachment{}, errors.New("缺少会话")
	}
	name = strings.TrimSpace(name)
	if filepath.Base(name) != name || name == "." || name == "" || strings.ContainsAny(name, "\x00\r\n/\\") {
		return Attachment{}, errors.New("文件名无效")
	}
	if len(name) > 128 {
		return Attachment{}, errors.New("文件名过长")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return Attachment{}, err
	}
	tmp, err := os.CreateTemp(s.dir, ".upload-*")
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
	meta, err := json.Marshal(attachment)
	if err != nil {
		return Attachment{}, err
	}
	if err := os.WriteFile(s.metaPath(sha), meta, 0o600); err != nil {
		return Attachment{}, err
	}
	// The object name is its hash, so a concurrent duplicate upload is
	// interchangeable. Rename last so readers never see a partial object.
	if _, err := os.Stat(s.objectPath(sha)); err == nil {
		return attachment, nil
	}
	if err := os.Rename(tmpName, s.objectPath(sha)); err != nil {
		return Attachment{}, err
	}
	return attachment, nil
}

func (s *Store) Meta(sessionKey, sha string) (Attachment, error) {
	if !digestPattern.MatchString(sha) {
		return Attachment{}, errors.New("附件标识无效")
	}
	raw, err := os.ReadFile(s.metaPath(sha))
	if err != nil {
		return Attachment{}, err
	}
	var attachment Attachment
	if err := json.Unmarshal(raw, &attachment); err != nil {
		return Attachment{}, err
	}
	if attachment.SessionKey != sessionKey {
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
	return attachment, file, nil
}
