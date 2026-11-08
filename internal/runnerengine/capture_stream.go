package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentrepo/internal/content"
	"agentrepo/internal/platform/atomicfile"
)

// maxCheckpointMetadataBytes bounds every metadata object the runner reads
// whole: the manifest, never a native main file or a code bundle.
const maxCheckpointMetadataBytes int64 = 16 << 20

// sha256Hex returns the lowercase hex SHA-256 of raw.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// readCheckpointMetadataFile is only for bounded manifests, never native main
// files or bundles. Stat admission occurs before allocating the result buffer.
func readCheckpointMetadataFile(ctx context.Context, path string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, errors.New("checkpoint metadata is not regular")
	}
	if limit < 0 || limit > content.MaxObjectSize || entry.Size() > limit {
		return nil, errCheckpointObjectTooLarge
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(entry, info) || info.Size() > limit {
		return nil, errSourceChanged
	}
	raw, err := io.ReadAll(io.LimitReader(canonicalContextReader{ctx: ctx, src: f}, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errCheckpointObjectTooLarge
	}
	if err := checkpointObjectUnchanged(f, path, info); err != nil {
		return nil, err
	}
	return raw, nil
}

// stageCheckpointObject freezes one export object without reading the entire
// native file or code bundle into memory. Only a complete fsynced copy receives
// a digest pathname; an existing mismatched object is never silently repaired.
var errCheckpointObjectTooLarge = errors.New("checkpoint object exceeds its admission limit")

func stageCheckpointObject(ctx context.Context, dir, path string) (string, error) {
	return stageCheckpointObjectLimited(ctx, dir, path, content.MaxObjectSize)
}

func stageCheckpointObjectLimited(ctx context.Context, dir, path string, limit int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("checkpoint export object is not regular")
	}
	if limit < 0 || info.Size() > limit {
		return "", fmt.Errorf("%w: %d > %d", errCheckpointObjectTooLarge, info.Size(), limit)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".capture-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	defer os.Remove(name)
	h := sha256.New()
	n, copyErr := io.CopyBuffer(io.MultiWriter(tmp, h), canonicalContextReader{ctx: ctx, src: src}, make([]byte, 1<<20))
	if copyErr != nil {
		_ = tmp.Close()
		return "", copyErr
	}
	if n != info.Size() {
		_ = tmp.Close()
		return "", errSourceChanged
	}
	after, err := src.Stat()
	atPath, pathErr := os.Stat(path)
	if err != nil || pathErr != nil || !os.SameFile(info, after) || !os.SameFile(after, atPath) || after.Size() != info.Size() || after.ModTime() != info.ModTime() {
		_ = tmp.Close()
		return "", errSourceChanged
	}
	if err := ctx.Err(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	target := filepath.Join(dir, digest)
	if existing, err := os.Lstat(target); err == nil {
		if !existing.Mode().IsRegular() || existing.Size() != n {
			return "", fmt.Errorf("private checkpoint object is inconsistent")
		}
		got, size, err := hashBaselineFile(ctx, target)
		if err != nil {
			return "", err
		}
		if got != digest || size != n {
			return "", fmt.Errorf("private checkpoint object checksum mismatch")
		}
		return digest, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := atomicfile.Replace(name, target); err != nil {
		return "", err
	}
	return digest, nil
}
