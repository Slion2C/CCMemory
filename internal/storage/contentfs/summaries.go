package contentfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/handoff"
	"agentrepo/internal/platform/atomicfile"
)

// SummaryDir is the content-addressed tree for handoff summary bodies. It is
// separate from the blob CAS so object GC and upload accounting never treat a
// summary as an unreferenced attachment.
func SummaryDir(dataDir string) string {
	return filepath.Join(dataDir, "hub", "handoff-summaries")
}

// SummaryStore is a filesystem-backed handoff.SummaryCAS.
type SummaryStore struct {
	root string
}

// NewSummaryStore opens the summary CAS below dataDir.
func NewSummaryStore(dataDir string) *SummaryStore {
	return &SummaryStore{root: SummaryDir(dataDir)}
}

var _ handoff.SummaryCAS = (*SummaryStore)(nil)

// PutSummary stores body under its SHA-256. Identical content is deduplicated
// and returns the same digest.
func (s *SummaryStore) PutSummary(ctx context.Context, body []byte) (handoff.SummaryDigest, error) {
	if err := ctx.Err(); err != nil {
		return handoff.SummaryDigest{}, err
	}
	sum := sha256.Sum256(body)
	digest := handoff.SummaryDigest{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(body))}
	path := s.path(digest.SHA256)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return handoff.SummaryDigest{}, fmt.Errorf("无法创建摘要目录：%w", err)
	}
	if existing, err := os.ReadFile(path); err == nil {
		if bytes.Equal(existing, body) {
			return digest, nil
		}
		return handoff.SummaryDigest{}, handoff.ErrSummaryCorrupt
	} else if !errors.Is(err, os.ErrNotExist) {
		return handoff.SummaryDigest{}, fmt.Errorf("无法读取已有摘要：%w", err)
	}
	if err := atomicfile.Write(path, body); err != nil {
		return handoff.SummaryDigest{}, fmt.Errorf("无法写入摘要：%w", err)
	}
	return digest, nil
}

// GetSummary reads and verifies the body named by sha256.
func (s *SummaryStore) GetSummary(ctx context.Context, digestHex string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !handoff.ValidSHA256(digestHex) {
		return nil, handoff.ErrSummaryInvalidDigest
	}
	body, err := os.ReadFile(s.path(digestHex))
	if errors.Is(err, os.ErrNotExist) {
		return nil, handoff.ErrSummaryNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("无法读取摘要：%w", err)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != digestHex {
		return nil, handoff.ErrSummaryCorrupt
	}
	return body, nil
}

// DeleteSummary removes the body named by sha256. It is idempotent: an absent
// file means cleanup already happened.
func (s *SummaryStore) DeleteSummary(ctx context.Context, digestHex string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !handoff.ValidSHA256(digestHex) {
		return handoff.ErrSummaryInvalidDigest
	}
	if err := os.Remove(s.path(digestHex)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("无法删除摘要：%w", err)
	}
	return nil
}

func (s *SummaryStore) path(digestHex string) string {
	return filepath.Join(s.root, digestHex[:2], digestHex)
}
