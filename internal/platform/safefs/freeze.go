package safefs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/atomicfile"
)

var (
	// ErrSourceChanged means the source path no longer names the file that was
	// opened: a link, rename, truncation or write changed it during the read.
	ErrSourceChanged = errors.New("native source changed during a transcript read")
	// ErrObjectTooLarge means the admitted size or a caller limit was exceeded.
	ErrObjectTooLarge = errors.New("checkpoint object exceeds its admission limit")
	// ErrNotRegular means a metadata or export object is not a regular file.
	ErrNotRegular = errors.New("checkpoint file is not regular")
	// ErrLinkedPath means an existing path component is a link or irregular.
	ErrLinkedPath = errors.New("linked or irregular path")
)

// MaxMetadataBytes bounds every metadata object read whole: a manifest or a
// baseline task, never a native main file or a code bundle.
const MaxMetadataBytes int64 = 16 << 20

// SHA256Hex returns the lowercase hex SHA-256 of raw.
func SHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ContextReader stops a streamed copy as soon as ctx is done.
type ContextReader struct {
	ctx context.Context
	src io.Reader
}

// NewContextReader wraps src with the context check used by every streamed
// freeze, hash and bounded metadata read.
func NewContextReader(ctx context.Context, src io.Reader) ContextReader {
	return ContextReader{ctx: ctx, src: src}
}

func (r ContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// ReadBounded reads at most limit bytes from a regular file. Stat admission
// happens before allocating the result buffer; the open handle is rechecked
// against the path before the bytes are returned.
func ReadBounded(ctx context.Context, path string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: checkpoint metadata", ErrNotRegular)
	}
	if limit < 0 || entry.Size() > limit {
		return nil, ErrObjectTooLarge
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
		return nil, ErrSourceChanged
	}
	raw, err := io.ReadAll(io.LimitReader(NewContextReader(ctx, f), limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, ErrObjectTooLarge
	}
	if err := unchanged(f, path, info); err != nil {
		return nil, err
	}
	return raw, nil
}

// Freeze copies one file into a digest-addressed object directory without
// reading the whole source into memory. Only a complete fsynced copy receives
// a digest pathname; an existing mismatched object is never silently repaired.
func Freeze(ctx context.Context, dir, path string, limit int64) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	src, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%w: checkpoint export object", ErrNotRegular)
	}
	if limit < 0 || info.Size() > limit {
		return "", 0, fmt.Errorf("%w: %d > %d", ErrObjectTooLarge, info.Size(), limit)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, ".capture-*")
	if err != nil {
		return "", 0, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	h := sha256.New()
	n, copyErr := io.CopyBuffer(io.MultiWriter(tmp, h), NewContextReader(ctx, src), make([]byte, 1<<20))
	if copyErr != nil {
		_ = tmp.Close()
		return "", 0, copyErr
	}
	if n != info.Size() {
		_ = tmp.Close()
		return "", 0, ErrSourceChanged
	}
	after, err := src.Stat()
	atPath, pathErr := os.Stat(path)
	if err != nil || pathErr != nil || !os.SameFile(info, after) || !os.SameFile(after, atPath) || after.Size() != info.Size() || after.ModTime() != info.ModTime() {
		_ = tmp.Close()
		return "", 0, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	target := filepath.Join(dir, digest)
	if existing, err := os.Lstat(target); err == nil {
		if !existing.Mode().IsRegular() || existing.Size() != n {
			return "", 0, fmt.Errorf("private checkpoint object is inconsistent")
		}
		got, size, err := Hash(ctx, target)
		if err != nil {
			return "", 0, err
		}
		if got != digest || size != n {
			return "", 0, fmt.Errorf("private checkpoint object checksum mismatch")
		}
		return digest, n, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", 0, err
	}
	if err := atomicfile.Replace(name, target); err != nil {
		return "", 0, err
	}
	return digest, n, nil
}

// Hash streams a file through SHA-256 and checks ctx between chunks.
func Hash(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return "", n, err
		}
		m, rerr := f.Read(buf)
		h.Write(buf[:m])
		n += int64(m)
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return "", n, rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// unchanged rechecks that the open handle still names the same file at the
// path with the same size and modification time.
func unchanged(f *os.File, path string, before os.FileInfo) error {
	after, err := f.Stat()
	if err != nil {
		return err
	}
	atPath, err := os.Stat(path)
	if err != nil {
		return ErrSourceChanged
	}
	if !os.SameFile(before, after) || !os.SameFile(after, atPath) || after.Size() != before.Size() || after.ModTime() != before.ModTime() {
		return ErrSourceChanged
	}
	return nil
}
